// Package authz decides who may do what, in the style of Google's Zanzibar
// (the system behind Drive and YouTube sharing).
//
// Permissions are stored as relation tuples, each a plain fact:
//
//	app:notes#owner@user:kanchana@example.com      Kanchana owns notes
//	app:notes#viewer@group:eng#member              members of eng can view notes
//	group:eng#member@user:sam@example.com          Sam is in eng
//	app:wiki#viewer@user:*                         anyone signed in can view wiki
//	app:wiki#viewer@domain:example.com             anyone with an @example.com address
//
// A schema says how relations combine: "view" is viewer OR editor OR owner,
// so sharing as editor also lets someone view. Check answers "does this user
// have this permission on this object?" by walking the tuples, which handles
// groups inside groups, and is safe against cycles (a group that contains
// itself) and runaway depth.
package authz

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Object names a thing: "app:notes", "group:eng".
type Object struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func (o Object) String() string { return o.Type + ":" + o.ID }

// Subject is who a tuple grants to: a user ("user:sam@x.com"), every signed-in
// user ("user:*"), everyone with an email domain ("domain:x.com"), or a userset,
// the members of a relation on another object ("group:eng#member").
type Subject struct {
	Object   Object `json:"object"`
	Relation string `json:"relation,omitempty"` // set for usersets
}

func (s Subject) String() string {
	if s.Relation != "" {
		return s.Object.String() + "#" + s.Relation
	}
	return s.Object.String()
}

// Tuple is one stored fact: Subject has Relation on Object.
type Tuple struct {
	Object   Object  `json:"object"`
	Relation string  `json:"relation"`
	Subject  Subject `json:"subject"`
}

func (t Tuple) String() string {
	return t.Object.String() + "#" + t.Relation + "@" + t.Subject.String()
}

// ---- schema

// Rule is one way to have a relation:
//   - Direct: a tuple grants it ("this" in Zanzibar);
//   - Computed: having another relation on the same object (owner => editor);
//   - FromRelation/Via: having Computed on an object linked by a tuple
//     (Zanzibar's tuple_to_userset; not used by Haven's schema yet, kept for
//     folders and teams in later milestones).
type Rule struct {
	Direct   bool
	Computed string
	Via      string // the linking relation on this object, e.g. "parent"
}

// Definition lists, per relation of one object type, the rules that grant it
// and which kinds of subject may be written directly.
type Definition struct {
	Relations map[string][]Rule
	Allowed   map[string][]string // relation -> allowed subject kinds: "user", "user:*", "domain", "group#member"
}

// Schema maps object types to their definitions.
type Schema map[string]Definition

// HavenSchema is the permission model for Haven. "view", "deploy" and
// "share" are the permissions checked; owner, editor and viewer are the
// roles people are given.
var HavenSchema = Schema{
	"group": {
		Relations: map[string][]Rule{
			"member": {{Direct: true}},
		},
		Allowed: map[string][]string{"member": {"user", "group#member"}},
	},
	"app": {
		Relations: map[string][]Rule{
			"owner":  {{Direct: true}},
			"editor": {{Direct: true}},
			"viewer": {{Direct: true}},
			"share":  {{Computed: "owner"}},
			"deploy": {{Computed: "owner"}, {Computed: "editor"}},
			"view":   {{Computed: "owner"}, {Computed: "editor"}, {Computed: "viewer"}},
		},
		Allowed: map[string][]string{
			"owner":  {"user"},
			"editor": {"user", "group#member"},
			"viewer": {"user", "user:*", "domain", "group#member"},
		},
	},
}

// ---- engine

// MaxDepth bounds how many links a check follows; deeper means a misbuilt or
// hostile set of groups, and the check fails closed.
const MaxDepth = 32

// ErrTooDeep means a check gave up at MaxDepth. Callers must treat it as deny.
var ErrTooDeep = errors.New("authz: too many nested groups")

// Engine stores tuples and answers checks. Safe for concurrent use.
type Engine struct {
	schema Schema

	mu     sync.RWMutex
	tuples map[string]Tuple // by Tuple.String()
	// indirect indexes, per "app:notes#viewer", the tuples whose subject is not
	// one specific user: groups (usersets) and domains. A check finds a
	// specific user's tuple by its key in O(1) and only scans these.
	indirect map[string]map[string]bool
	revision uint64
}

// New returns an empty engine for schema.
func New(schema Schema) *Engine {
	return &Engine{schema: schema, tuples: map[string]Tuple{}, indirect: map[string]map[string]bool{}}
}

// Revision counts writes; a check is consistent with every write up to the
// revision current when it started (Zanzibar's "zookie", simplified).
func (e *Engine) Revision() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.revision
}

// Validate checks a tuple against the schema before it is written.
func (e *Engine) Validate(t Tuple) error {
	def, ok := e.schema[t.Object.Type]
	if !ok {
		return fmt.Errorf("authz: unknown object type %q", t.Object.Type)
	}
	if t.Object.ID == "" || strings.ContainsAny(t.Object.ID, "#@ ") {
		return fmt.Errorf("authz: bad object id %q", t.Object.ID)
	}
	rules, ok := def.Relations[t.Relation]
	if !ok {
		return fmt.Errorf("authz: %s has no relation %q", t.Object.Type, t.Relation)
	}
	direct := false
	for _, r := range rules {
		direct = direct || r.Direct
	}
	if !direct {
		return fmt.Errorf("authz: %s#%s is computed and cannot be granted directly", t.Object.Type, t.Relation)
	}
	kind := subjectKind(t.Subject)
	for _, k := range def.Allowed[t.Relation] {
		if k == kind {
			return nil
		}
	}
	return fmt.Errorf("authz: %s#%s cannot be granted to %s", t.Object.Type, t.Relation, t.Subject)
}

func subjectKind(s Subject) string {
	switch {
	case s.Relation != "":
		return s.Object.Type + "#" + s.Relation
	case s.Object.Type == "user" && s.Object.ID == "*":
		return "user:*"
	default:
		return s.Object.Type
	}
}

// Write adds and removes tuples atomically and returns the new revision.
// Adding a tuple that exists, or removing one that does not, is not an error.
func (e *Engine) Write(add, remove []Tuple) (uint64, error) {
	for _, t := range add {
		if err := e.Validate(t); err != nil {
			return 0, err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, t := range remove {
		key := t.String()
		if _, ok := e.tuples[key]; ok {
			delete(e.tuples, key)
			delete(e.indirect[objRel(t.Object, t.Relation)], key)
		}
	}
	for _, t := range add {
		key := t.String()
		e.tuples[key] = t
		if t.Subject.Relation != "" || t.Subject.Object.Type != "user" {
			or := objRel(t.Object, t.Relation)
			if e.indirect[or] == nil {
				e.indirect[or] = map[string]bool{}
			}
			e.indirect[or][key] = true
		}
	}
	e.revision++
	return e.revision, nil
}

// Tuples returns every stored tuple, sorted (for saving and listing).
func (e *Engine) Tuples() []Tuple {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Tuple, 0, len(e.tuples))
	for _, t := range e.tuples {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// DeleteObject removes every tuple on obj and every tuple granting obj's
// relations to others (used when an app or group is deleted).
func (e *Engine) DeleteObject(obj Object) uint64 {
	var remove []Tuple
	for _, t := range e.Tuples() {
		if t.Object == obj || t.Subject.Object == obj {
			remove = append(remove, t)
		}
	}
	rev, _ := e.Write(nil, remove)
	return rev
}

func objRel(o Object, rel string) string { return o.String() + "#" + rel }

// Check reports whether user (an email address) has relation on obj. On
// ErrTooDeep the answer is false: authorization fails closed.
func (e *Engine) Check(obj Object, relation, user string) (bool, error) {
	path, err := e.Explain(obj, relation, user)
	return path != nil, err
}

// Explain is Check that also returns why: the chain of tuples and rules that
// grants access, from the object down to the user. nil means no access.
func (e *Engine) Explain(obj Object, relation, user string) ([]string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	c := &checker{e: e, user: strings.ToLower(user), visiting: map[string]bool{}, memo: map[string][]string{}}
	path, err := c.check(obj, relation, 0)
	if err != nil {
		return nil, err
	}
	return path, nil
}

type checker struct {
	e        *Engine
	user     string
	visiting map[string]bool     // on the current path: cycle guard
	memo     map[string][]string // finished sub-checks in this Check
}

// check returns a non-nil path if c.user has relation on obj.
func (c *checker) check(obj Object, relation string, depth int) ([]string, error) {
	if depth > MaxDepth {
		return nil, ErrTooDeep
	}
	key := objRel(obj, relation)
	if path, done := c.memo[key]; done {
		return path, nil
	}
	if c.visiting[key] {
		return nil, nil // a cycle adds nothing new; other branches still count
	}
	c.visiting[key] = true
	defer delete(c.visiting, key)

	def, ok := c.e.schema[obj.Type]
	if !ok {
		return nil, nil
	}
	var result []string
	for _, rule := range def.Relations[relation] {
		var path []string
		var err error
		switch {
		case rule.Direct:
			path, err = c.direct(obj, relation, depth)
		case rule.Via != "":
			path, err = c.via(obj, rule, depth)
		case rule.Computed != "":
			path, err = c.check(obj, rule.Computed, depth+1)
			if path != nil {
				path = append([]string{fmt.Sprintf("%s: %s implies %s", obj, rule.Computed, relation)}, path...)
			}
		}
		if err != nil {
			return nil, err
		}
		if path != nil {
			result = path
			break
		}
	}
	c.memo[key] = result
	return result, nil
}

// direct looks at tuples written for obj#relation: first the user's own
// tuple and "anyone" by key, then domains and groups.
func (c *checker) direct(obj Object, relation string, depth int) ([]string, error) {
	prefix := objRel(obj, relation) + "@"
	for _, id := range []string{c.user, "*"} {
		if t, ok := c.e.tuples[prefix+"user:"+id]; ok {
			return []string{t.String()}, nil
		}
	}
	keys := c.e.indirect[objRel(obj, relation)]
	ordered := make([]string, 0, len(keys)) // sorted: the same explanation every time
	for k := range keys {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)
	for _, k := range ordered {
		t := c.e.tuples[k]
		s := t.Subject
		switch {
		case s.Relation != "": // members of another object's relation
			sub, err := c.check(s.Object, s.Relation, depth+1)
			if err != nil {
				return nil, err
			}
			if sub != nil {
				return append([]string{t.String()}, sub...), nil
			}
		case s.Object.Type == "domain" && strings.HasSuffix(c.user, "@"+strings.ToLower(s.Object.ID)):
			return []string{t.String()}, nil
		}
	}
	return nil, nil
}

// via follows a linking relation: obj#Via@other, then checks Computed on other.
func (c *checker) via(obj Object, rule Rule, depth int) ([]string, error) {
	for k := range c.e.indirect[objRel(obj, rule.Via)] {
		t := c.e.tuples[k]
		sub, err := c.check(t.Subject.Object, rule.Computed, depth+1)
		if err != nil {
			return nil, err
		}
		if sub != nil {
			return append([]string{t.String()}, sub...), nil
		}
	}
	return nil, nil
}

// Grant is a direct grant on an object, as listed by Access.
type Grant struct {
	Relation string `json:"relation"`
	Subject  string `json:"subject"`
}

// Access lists who was granted what directly on obj (groups are not
// expanded), for "who can see this app?".
func (e *Engine) Access(obj Object) []Grant {
	out := []Grant{} // [] not null in JSON
	for _, t := range e.Tuples() {
		if t.Object == obj {
			out = append(out, Grant{Relation: t.Relation, Subject: t.Subject.String()})
		}
	}
	return out
}

// ---- parsing, for the CLI and API

// ParseObject parses "app:notes".
func ParseObject(s string) (Object, error) {
	typ, id, ok := strings.Cut(s, ":")
	if !ok || typ == "" || id == "" {
		return Object{}, fmt.Errorf("authz: %q is not type:id", s)
	}
	return Object{Type: typ, ID: id}, nil
}

// ParseSubject parses "user:sam@x.com", "user:*", "domain:x.com" or
// "group:eng#member". A bare email means that user; "@x.com" means the domain;
// "anyone" means every signed-in user.
func ParseSubject(s string) (Subject, error) {
	switch {
	case s == "anyone":
		return Subject{Object: Object{Type: "user", ID: "*"}}, nil
	case strings.HasPrefix(s, "@") && len(s) > 1:
		return Subject{Object: Object{Type: "domain", ID: strings.ToLower(s[1:])}}, nil
	case !strings.Contains(s, ":") && strings.Contains(s, "@"):
		return Subject{Object: Object{Type: "user", ID: strings.ToLower(s)}}, nil
	}
	objPart, rel, _ := strings.Cut(s, "#")
	obj, err := ParseObject(objPart)
	if err != nil {
		return Subject{}, err
	}
	if obj.Type == "user" || obj.Type == "domain" {
		obj.ID = strings.ToLower(obj.ID)
	}
	return Subject{Object: obj, Relation: rel}, nil
}
