package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/clouvet/sprite-swarm/internal/config"
)

func TestWriteMemoryIndexAndGet(t *testing.T) {
	brain := newFakeBrain()
	now := time.Unix(50_000_000, 0)
	a := newService(brain, config.Config{AgentID: "agent-a"})
	a.now = func() time.Time { now = now.Add(time.Second); return now }

	e1, err := a.WriteMemory(context.Background(), "auth pattern", "use OAuth via gateway", []string{"auth"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteMemory(context.Background(), "build note", "go build ./...", nil); err != nil {
		t.Fatal(err)
	}

	// A different agent reads the shared index (memory is fleet-wide, not per-agent).
	b := newService(brain, config.Config{AgentID: "agent-b"})
	idx, err := b.MemoryIndex(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(idx) != 2 {
		t.Fatalf("expected 2 memory headers, got %d", len(idx))
	}
	// Newest first.
	if idx[0].Title != "build note" {
		t.Fatalf("expected newest 'build note' first, got %q", idx[0].Title)
	}
	// Headers carry no body.
	for _, h := range idx {
		if h.Author != "agent-a" {
			t.Errorf("unexpected author %q", h.Author)
		}
	}

	// On-demand body retrieval.
	full, err := b.GetMemory(context.Background(), "agent-a", e1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if full.Text != "use OAuth via gateway" {
		t.Fatalf("body mismatch: %q", full.Text)
	}
}

func TestMemoryContextRendersIndexOnly(t *testing.T) {
	brain := newFakeBrain()
	now := time.Unix(60_000_000, 0)
	a := newService(brain, config.Config{AgentID: "agent-a"})
	a.now = func() time.Time { return now }
	a.WriteMemory(context.Background(), "secret-titled note", "BODY_SHOULD_NOT_APPEAR", []string{"x"})

	ctxText, err := a.MemoryContext(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ctxText, "secret-titled note") {
		t.Fatalf("context should list the title: %q", ctxText)
	}
	if strings.Contains(ctxText, "BODY_SHOULD_NOT_APPEAR") {
		t.Fatal("context must NOT include memory bodies (index only)")
	}
}

func TestMemorySurvivesRemoveAgent(t *testing.T) {
	brain := newFakeBrain()
	now := time.Unix(70_000_000, 0)
	a := newService(brain, config.Config{AgentID: "wk-1"})
	a.now = func() time.Time { return now }
	a.Register(context.Background())
	a.WriteMemory(context.Background(), "learning", "durable knowledge", nil)

	// Reap the worker — coordination entry gone, memory MUST remain.
	if err := a.RemoveAgent(context.Background(), "wk-1"); err != nil {
		t.Fatal(err)
	}
	idx, _ := a.MemoryIndex(context.Background())
	if len(idx) != 1 {
		t.Fatalf("memory must outlive the reaped worker, got %d entries", len(idx))
	}
	roster, _ := a.roster(context.Background())
	if len(roster) != 0 {
		t.Fatalf("coordination entry should be gone after reap, got %+v", roster)
	}
}

// TestMemoryIndexCachesImmutableEntries verifies the index GETs each entry body
// only once: entries are immutable, so repeated index builds (every heartbeat tick
// in production) must not re-fetch bodies already cached — only brand-new keys.
func TestMemoryIndexCachesImmutableEntries(t *testing.T) {
	brain := newFakeBrain()
	now := time.Unix(90_000_000, 0)
	a := newService(brain, config.Config{AgentID: "agent-a"})
	a.now = func() time.Time { now = now.Add(time.Second); return now }
	a.WriteMemory(context.Background(), "one", "body one", nil)
	a.WriteMemory(context.Background(), "two", "body two", nil)

	reader := newService(brain, config.Config{AgentID: "reader"})

	// First build fetches both bodies.
	brain.gets = 0
	if idx, _ := reader.MemoryIndex(context.Background()); len(idx) != 2 {
		t.Fatalf("want 2 headers, got %d", len(idx))
	}
	if brain.gets != 2 {
		t.Fatalf("first index build: want 2 GETs, got %d", brain.gets)
	}

	// Second build: everything cached -> zero GETs.
	brain.gets = 0
	if idx, _ := reader.MemoryIndex(context.Background()); len(idx) != 2 {
		t.Fatalf("want 2 headers on rebuild, got %d", len(idx))
	}
	if brain.gets != 0 {
		t.Fatalf("cached index build: want 0 GETs, got %d", brain.gets)
	}

	// A new entry appears: only the new body is fetched.
	a.WriteMemory(context.Background(), "three", "body three", nil)
	brain.gets = 0
	if idx, _ := reader.MemoryIndex(context.Background()); len(idx) != 3 {
		t.Fatalf("want 3 headers, got %d", len(idx))
	}
	if brain.gets != 1 {
		t.Fatalf("after one new entry: want 1 GET, got %d", brain.gets)
	}
}
