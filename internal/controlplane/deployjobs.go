package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/jobs"
	"github.com/Kanchi11/haven/internal/store"
)

// Deploys go through the job queue, so a deploy outlives the control plane
// that accepted it: with a shared queue (Postgres) and shared blobs, a
// control plane that takes over claims the deploys its predecessor had not
// finished and runs them from the uploaded source, kept as a blob.

const (
	deployKind  = "deploy"
	deployLease = time.Minute
)

type deployJob struct {
	App     string `json:"app"`
	Release string `json:"release"`
	Source  string `json:"source,omitempty"` // SHA-256 of the packed source, in Blobs
}

// enqueueDeploy keeps the release's source where any control plane can
// read it and queues the deploy.
func (s *Server) enqueueDeploy(app, id string) error {
	job := deployJob{App: app, Release: id}
	if s.cfg.Blobs != nil {
		var buf bytes.Buffer
		if _, err := archive.Pack(filepath.Join(s.releaseDir(app, id), "src"), &buf, archive.DefaultLimits); err != nil {
			return err
		}
		sum := sha256.Sum256(buf.Bytes())
		job.Source = hex.EncodeToString(sum[:])
		ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
		err := s.cfg.Blobs.PutArtifact(ctx, job.Source, buf.Bytes())
		cancel()
		if err != nil {
			return fmt.Errorf("keep the source: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if _, err := s.cfg.Jobs.Enqueue(ctx, deployKind, job, 3); err != nil {
		return err
	}
	select {
	case s.jobsCh <- struct{}{}:
	default:
	}
	return nil
}

// pendingDeploys returns the releases with a deploy still queued.
func (s *Server) pendingDeploys() map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := s.cfg.Jobs.Pending(ctx, deployKind)
	out := map[string]bool{}
	if err != nil {
		s.cfg.Log.Warn("list queued deploys", "err", err)
		return out
	}
	for _, j := range list {
		var d deployJob
		if j.State == "ready" && json.Unmarshal(j.Payload, &d) == nil {
			out[d.Release] = true
		}
	}
	return out
}

// deployWorker claims deploy jobs and runs them, until Close.
func (s *Server) deployWorker() {
	defer s.wg.Done()
	for {
		job, err := s.cfg.Jobs.Claim(s.ctx, []string{deployKind}, deployLease)
		if err != nil && s.ctx.Err() == nil {
			s.cfg.Log.Warn("claim a deploy", "err", err)
		}
		if job == nil {
			select {
			case <-s.ctx.Done():
				return
			case <-s.jobsCh:
			case <-time.After(2 * time.Second): // retries and leases that ran out elsewhere
			}
			continue
		}
		s.runDeployJob(job)
	}
}

func (s *Server) runDeployJob(job *jobs.Job) {
	// Hold the lease while the deploy runs.
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(deployLease / 3)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := s.cfg.Jobs.Extend(ctx, job.ID, deployLease)
				cancel()
				if err != nil {
					s.cfg.Log.Warn("deploy lease", "job", job.ID, "err", err)
				}
			}
		}
	}()
	err := s.runDeploy(job)
	close(done)
	if s.ctx.Err() != nil {
		// Shutting down (or no longer the leader): leave the job to run
		// out its lease, so the next control plane runs the deploy again.
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		s.cfg.Log.Warn("deploy job", "job", job.ID, "attempt", job.Attempts, "err", err)
		err = s.cfg.Jobs.Fail(ctx, job.ID, err)
	} else {
		err = s.cfg.Jobs.Complete(ctx, job.ID)
	}
	if err != nil {
		s.cfg.Log.Warn("finish deploy job", "job", job.ID, "err", err)
	}
}

// runDeploy runs one queued deploy. An error means it could not start and
// should be tried again; a failed build is a finished deploy.
func (s *Server) runDeploy(job *jobs.Job) error {
	var d deployJob
	if err := json.Unmarshal(job.Payload, &d); err != nil || ValidName(d.App) != nil {
		return fmt.Errorf("bad deploy job: %s", job.Payload)
	}
	var status string
	s.store.View(func(st *store.State) {
		if r := st.Releases[d.Release]; r != nil {
			status = r.Status
		}
	})
	switch status {
	case "":
		return nil // the app was deleted since
	case store.Live:
		return nil // finished before its worker could say so
	}
	src := filepath.Join(s.releaseDir(d.App, d.Release), "src")
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		if err := s.fetchSource(d, src); err != nil {
			return err
		}
	}
	if status != store.Building { // interrupted: start it again
		err := s.store.Update(func(st *store.State) error {
			if r := st.Releases[d.Release]; r != nil {
				r.Status, r.Error, r.Finished = store.Building, "", time.Time{}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if job.Attempts > 1 {
		s.cfg.Log.Info("resuming a deploy", "app", d.App, "release", d.Release, "attempt", job.Attempts)
	}
	s.deploy(d.App, d.Release)
	return nil
}

// fetchSource brings a release's uploaded source from shared storage.
func (s *Server) fetchSource(d deployJob, src string) error {
	if d.Source == "" || s.cfg.Blobs == nil {
		return fmt.Errorf("release %s: its source is not on this machine and was not shared", d.Release)
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	data, err := s.cfg.Blobs.GetArtifact(ctx, d.Source)
	cancel()
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != d.Source {
		return fmt.Errorf("release %s: shared source does not match its name", d.Release)
	}
	os.RemoveAll(src)
	if err := os.MkdirAll(src, 0o755); err != nil {
		return err
	}
	return archive.Extract(bytes.NewReader(data), src, archive.DefaultLimits)
}
