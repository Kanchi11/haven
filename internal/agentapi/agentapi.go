// Package agentapi holds the messages between the control plane and node
// agents. Agents authenticate with the node token; everything flows over
// three calls, all started by the agent (so agents can sit behind NAT):
//
//	POST /v1/nodes/{name}/heartbeat     every second: "I am alive, here is what I run"
//	GET  /v1/nodes/{name}/assignments   long poll: "what should I run?"
//	POST /v1/nodes/{name}/logs          batches of app output
//
// plus GET /v1/artifacts/{sha256} to download a release's source.
package agentapi

import "time"

// Instance states, as an agent reports them.
const (
	Building = "building"
	Starting = "starting"
	Ready    = "ready"   // answering HTTP; routers may send traffic
	Crashed  = "crashed" // exited; the agent restarts it after a back-off
	Failed   = "failed"  // could not be built or started; Error says why
)

// InstanceStatus is one running copy of an app on a node.
type InstanceStatus struct {
	ID       string `json:"id"`
	App      string `json:"app"`
	Release  string `json:"release"`
	Gen      int    `json:"gen"`
	State    string `json:"state"`
	Port     int    `json:"port,omitempty"`
	Error    string `json:"error,omitempty"`
	Restarts int    `json:"restarts"`
}

// Heartbeat is sent by an agent every interval.
type Heartbeat struct {
	Addr       string           `json:"addr"` // where routers reach this node's apps
	CapacityMB int              `json:"capacity_mb"`
	Instances  []InstanceStatus `json:"instances"`
}

// HeartbeatReply tells the agent how long its lease lasts.
type HeartbeatReply struct {
	LeaseMS int64 `json:"lease_ms"`
}

// Assignment is one instance the node should run.
type Assignment struct {
	ID       string            `json:"id"`
	App      string            `json:"app"`
	Release  string            `json:"release"`
	Gen      int               `json:"gen"` // bumped when the app's configuration (secrets) changes
	Artifact string            `json:"artifact"`
	Build    [][]string        `json:"build,omitempty"`
	Start    string            `json:"start,omitempty"`   // empty: a static site
	Image    string            `json:"image,omitempty"`   // a container image, pinned by digest: run it instead
	Scratch  []string          `json:"scratch,omitempty"` // image folders that get an empty writable folder
	Egress   []string          `json:"egress,omitempty"`  // hosts the app may reach through its egress proxy
	Env      []string          `json:"env"`
	Redact   map[string]string `json:"redact,omitempty"` // secret name -> value, kept out of logs
	MemoryMB int               `json:"memory_mb"`
}

// Assignments is the full set for one node; the agent makes reality match it.
type Assignments struct {
	Epoch       string       `json:"epoch"`
	Version     uint64       `json:"version"`
	Assignments []Assignment `json:"assignments"`
	Apps        []string     `json:"apps"` // every app that exists; data of others may be deleted
}

// LogLine is one line of an app's output (or its build).
type LogLine struct {
	App     string    `json:"app"`
	Release string    `json:"release"`
	Time    time.Time `json:"time"`
	Stream  byte      `json:"stream"`
	Line    string    `json:"line"`
	Build   bool      `json:"build,omitempty"` // part of the release's build log
}

// LogBatch carries lines from an agent.
type LogBatch struct {
	Lines   []LogLine `json:"lines"`
	Dropped int       `json:"dropped,omitempty"` // lines lost because the agent's buffer was full
}
