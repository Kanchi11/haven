package authz

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func tuple(t *testing.T, s string) Tuple {
	t.Helper()
	// "app:notes#viewer@user:sam@x.com" -> object, relation, subject
	objRel, subj, ok := strings.Cut(s, "@")
	if !ok {
		t.Fatalf("bad tuple %q", s)
	}
	o, rel, _ := strings.Cut(objRel, "#")
	obj, err := ParseObject(o)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := ParseSubject(subj)
	if err != nil {
		t.Fatal(err)
	}
	return Tuple{Object: obj, Relation: rel, Subject: sub}
}

func engine(t *testing.T, tuples ...string) *Engine {
	t.Helper()
	e := New(HavenSchema)
	var add []Tuple
	for _, s := range tuples {
		add = append(add, tuple(t, s))
	}
	if _, err := e.Write(add, nil); err != nil {
		t.Fatal(err)
	}
	return e
}

func check(t *testing.T, e *Engine, obj, rel, user string) bool {
	t.Helper()
	o, _ := ParseObject(obj)
	ok, err := e.Check(o, rel, user)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestRolesImplyPermissions(t *testing.T) {
	e := engine(t,
		"app:notes#owner@user:kay@x.com",
		"app:notes#editor@user:ed@x.com",
		"app:notes#viewer@user:sam@x.com",
	)
	cases := []struct {
		user, perm string
		want       bool
	}{
		{"kay@x.com", "view", true}, {"kay@x.com", "deploy", true}, {"kay@x.com", "share", true},
		{"ed@x.com", "view", true}, {"ed@x.com", "deploy", true}, {"ed@x.com", "share", false},
		{"sam@x.com", "view", true}, {"sam@x.com", "deploy", false}, {"sam@x.com", "share", false},
		{"eve@evil.com", "view", false},
		{"SAM@X.COM", "view", true}, // emails compare case-insensitively
	}
	for _, c := range cases {
		if got := check(t, e, "app:notes", c.perm, c.user); got != c.want {
			t.Errorf("%s %s: got %v, want %v", c.user, c.perm, got, c.want)
		}
	}
}

func TestNestedGroups(t *testing.T) {
	e := engine(t,
		"app:wiki#viewer@group:eng#member",
		"group:eng#member@group:backend#member",
		"group:backend#member@group:db#member",
		"group:db#member@user:dee@x.com",
	)
	if !check(t, e, "app:wiki", "view", "dee@x.com") {
		t.Fatal("member of a group three levels down cannot view")
	}
	o, _ := ParseObject("app:wiki")
	path, _ := e.Explain(o, "view", "dee@x.com")
	want := []string{
		"app:wiki: viewer implies view",
		"app:wiki#viewer@group:eng#member",
		"group:eng#member@group:backend#member",
		"group:backend#member@group:db#member",
		"group:db#member@user:dee@x.com",
	}
	if strings.Join(path, "\n") != strings.Join(want, "\n") {
		t.Errorf("explain:\n%s\nwant:\n%s", strings.Join(path, "\n"), strings.Join(want, "\n"))
	}
	if check(t, e, "app:wiki", "deploy", "dee@x.com") {
		t.Error("viewer through a group got deploy")
	}
}

func TestCyclesTerminate(t *testing.T) {
	// a contains b, b contains a; c reaches the user only through a's other member.
	e := engine(t,
		"group:a#member@group:b#member",
		"group:b#member@group:a#member",
		"group:a#member@group:c#member",
		"group:c#member@user:cy@x.com",
		"app:loop#viewer@group:b#member",
	)
	if !check(t, e, "app:loop", "view", "cy@x.com") {
		t.Error("access through a cycle with an exit was missed")
	}
	if check(t, e, "app:loop", "view", "nobody@x.com") {
		t.Error("a cycle granted access to a stranger")
	}
}

func TestTooDeepFailsClosed(t *testing.T) {
	var ts []string
	for i := 0; i < MaxDepth+5; i++ {
		ts = append(ts, fmt.Sprintf("group:g%d#member@group:g%d#member", i, i+1))
	}
	ts = append(ts, fmt.Sprintf("group:g%d#member@user:deep@x.com", MaxDepth+5), "app:deep#viewer@group:g0#member")
	e := engine(t, ts...)
	o, _ := ParseObject("app:deep")
	ok, err := e.Check(o, "view", "deep@x.com")
	if ok || !errors.Is(err, ErrTooDeep) {
		t.Fatalf("got %v, %v; want false, ErrTooDeep", ok, err)
	}
}

func TestAnyoneAndDomain(t *testing.T) {
	e := engine(t,
		"app:wiki#viewer@user:*",
		"app:intranet#viewer@domain:wrth.it",
	)
	if !check(t, e, "app:wiki", "view", "random@gmail.com") {
		t.Error("anyone signed in cannot view a public-to-signed-in app")
	}
	if !check(t, e, "app:intranet", "view", "Kay@WRTH.it") {
		t.Error("domain member cannot view")
	}
	if check(t, e, "app:intranet", "view", "kay@notwrth.it") {
		t.Error("a look-alike domain was let in")
	}
	if check(t, e, "app:intranet", "view", "wrth.it@evil.com") {
		t.Error("domain in the local part was let in")
	}
}

func TestRevokeAndRevision(t *testing.T) {
	e := engine(t, "app:notes#viewer@user:sam@x.com")
	r1 := e.Revision()
	if _, err := e.Write(nil, []Tuple{tuple(t, "app:notes#viewer@user:sam@x.com")}); err != nil {
		t.Fatal(err)
	}
	if check(t, e, "app:notes", "view", "sam@x.com") {
		t.Fatal("access survived revoke")
	}
	if e.Revision() <= r1 {
		t.Error("revision did not move")
	}
}

func TestValidate(t *testing.T) {
	e := New(HavenSchema)
	bad := []string{
		"app:notes#view@user:sam@x.com",     // computed permission
		"app:notes#owner@group:eng#member",  // owners must be people
		"app:notes#owner@user:*",            // nobody may make "anyone" an owner
		"app:notes#editor@domain:x.com",     // domain-wide edit not allowed
		"app:notes#nonsense@user:sam@x.com", // unknown relation
		"widget:x#viewer@user:sam@x.com",    // unknown type
		"group:eng#member@user:*",           // groups list people
	}
	for _, s := range bad {
		if _, err := e.Write([]Tuple{tuple(t, s)}, nil); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	if e.Revision() != 0 || len(e.Tuples()) != 0 {
		t.Error("a rejected write changed state")
	}
}

func TestDeleteObject(t *testing.T) {
	e := engine(t,
		"app:notes#owner@user:kay@x.com",
		"app:notes#viewer@group:eng#member",
		"app:wiki#viewer@group:eng#member",
		"group:eng#member@user:sam@x.com",
	)
	e.DeleteObject(Object{"group", "eng"})
	if check(t, e, "app:wiki", "view", "sam@x.com") {
		t.Error("deleted group still grants access")
	}
	if !check(t, e, "app:notes", "view", "kay@x.com") {
		t.Error("unrelated grant removed")
	}
	if len(e.Access(Object{"app", "wiki"})) != 0 {
		t.Error("tuple pointing at the deleted group left behind")
	}
}

func TestParseSubject(t *testing.T) {
	cases := map[string]string{
		"Sam@X.com":        "user:sam@x.com",
		"anyone":           "user:*",
		"@Example.com":     "domain:example.com",
		"group:eng#member": "group:eng#member",
	}
	for in, want := range cases {
		s, err := ParseSubject(in)
		if err != nil || s.String() != want {
			t.Errorf("ParseSubject(%q) = %s, %v; want %s", in, s, err, want)
		}
	}
	for _, bad := range []string{"", "sam", "group:"} {
		if _, err := ParseSubject(bad); err == nil {
			t.Errorf("ParseSubject(%q) accepted", bad)
		}
	}
}

func TestConcurrentChecksAndWrites(t *testing.T) {
	e := engine(t, "app:notes#viewer@group:eng#member")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				u := fmt.Sprintf("u%d@x.com", j)
				e.Write([]Tuple{tuple(t, "group:eng#member@user:"+u)}, nil)
			}
		}(i)
		go func() {
			defer wg.Done()
			o := Object{"app", "notes"}
			for j := 0; j < 200; j++ {
				e.Check(o, "view", fmt.Sprintf("u%d@x.com", j))
			}
		}()
	}
	wg.Wait()
	if !check(t, e, "app:notes", "view", "u199@x.com") {
		t.Error("write lost under concurrency")
	}
}

// BenchmarkCheckNestedGroups measures a check through 10 levels of groups with
// 1,000 members each level.
func BenchmarkCheckNestedGroups(b *testing.B) {
	e := New(HavenSchema)
	var add []Tuple
	for lvl := 0; lvl < 10; lvl++ {
		add = append(add, Tuple{Object{"group", fmt.Sprint("g", lvl)}, "member",
			Subject{Object{"group", fmt.Sprint("g", lvl+1)}, "member"}})
		for m := 0; m < 1000; m++ {
			add = append(add, Tuple{Object{"group", fmt.Sprint("g", lvl)}, "member",
				Subject{Object: Object{"user", fmt.Sprintf("u%d-%d@x.com", lvl, m)}}})
		}
	}
	add = append(add, Tuple{Object{"group", "g10"}, "member", Subject{Object: Object{"user", "deep@x.com"}}},
		Tuple{Object{"app", "big"}, "viewer", Subject{Object{"group", "g0"}, "member"}})
	if _, err := e.Write(add, nil); err != nil {
		b.Fatal(err)
	}
	o := Object{"app", "big"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ok, _ := e.Check(o, "view", "deep@x.com"); !ok {
			b.Fatal("denied")
		}
	}
}
