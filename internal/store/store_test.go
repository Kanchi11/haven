package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdatePersistsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Update(func(st *State) error {
		st.Apps["notes"] = &App{Name: "notes", Created: time.Now(), Current: "r2"}
		st.Releases["r1"] = &Release{ID: "r1", App: "notes", Status: Superseded}
		st.Releases["r2"] = &Release{ID: "r2", App: "notes", Status: Live}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	again, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	again.View(func(st *State) {
		if st.Apps["notes"].Current != "r2" {
			t.Errorf("current = %q", st.Apps["notes"].Current)
		}
		rs := st.ReleasesOf("notes")
		if len(rs) != 2 || rs[0].ID != "r2" {
			t.Errorf("releases newest first = %v", rs)
		}
	})
}

func TestFailedUpdateChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, _ := OpenFile(path)
	s.Update(func(st *State) error { st.Apps["a"] = &App{Name: "a"}; return nil })
	boom := errors.New("boom")
	err := s.Update(func(st *State) error {
		st.Apps["b"] = &App{Name: "b"}
		delete(st.Apps, "a")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	s.View(func(st *State) {
		if st.Apps["a"] == nil || st.Apps["b"] != nil {
			t.Errorf("state changed by a failed update: %v", st.Apps)
		}
	})
	reloaded, _ := OpenFile(path)
	reloaded.View(func(st *State) {
		if len(st.Apps) != 1 {
			t.Errorf("file changed by a failed update: %v", st.Apps)
		}
	})
}

func TestCorruptFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(path, []byte("{not json"), 0o644)
	if _, err := OpenFile(path); err == nil {
		t.Fatal("corrupt state accepted")
	}
}

func TestNoTempFilesLeft(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenFile(filepath.Join(dir, "state.json"))
	for i := 0; i < 5; i++ {
		s.Update(func(st *State) error { return nil })
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("files in data dir: %d, want only state.json", len(entries))
	}
}
