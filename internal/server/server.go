// Package server is the HTTP front door: it serves the embedded PWA, the REST
// API (sessions, fleet), and the WebSocket endpoint, fronting the hub.
package server

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/clouvet/sprite-swarm/internal/buildinfo"
	"github.com/clouvet/sprite-swarm/internal/claudecli"
	"github.com/clouvet/sprite-swarm/internal/config"
	"github.com/clouvet/sprite-swarm/internal/hub"
	"github.com/clouvet/sprite-swarm/internal/secret"
	"github.com/clouvet/sprite-swarm/internal/spawn"
	"github.com/clouvet/sprite-swarm/internal/transcriptsync"
	"github.com/clouvet/sprite-swarm/web"

	"github.com/gorilla/websocket"
)

// Fleet is the brain capability the HTTP layer needs. Kept as an interface so the
// server doesn't depend on the concrete fleet package; main passes a
// *fleet.Service when a brain is configured, or nil otherwise.
type Fleet interface {
	Roster(ctx context.Context) (interface{}, error)
	AgentPresent(ctx context.Context, id string) (exists, present bool, err error)
	RemoveAgent(ctx context.Context, id string) error
	Dispatch(ctx context.Context, target, task, kind string) (interface{}, error)
	DrainInbox(ctx context.Context) error
	PeerStatus(ctx context.Context, target string) (interface{}, error)
	PeerResult(ctx context.Context, target, session string) (interface{}, error)
	PeerPending(ctx context.Context, target, session string) (interface{}, error)
	PrepareSelfUpdate(ctx context.Context) (bool, string, error)
	Reexec() error
	UpdateFleet(ctx context.Context, target string) (interface{}, error)
	UpgradeStatusValue(ctx context.Context) interface{}
	StageRelease(ctx context.Context) (string, error)
	PropagateFleetUpdate(ctx context.Context) (interface{}, error)
	ReloadFleet(ctx context.Context, target string) (interface{}, error)
	UpdateCLIFleet(ctx context.Context, target string) (interface{}, error)
	SearchFleet(ctx context.Context, query string, includeAsleep bool) (interface{}, error)
	Timezone(ctx context.Context) string
	SetTimezone(ctx context.Context, name string) error
	OperatorIdentity(ctx context.Context) string
	SetOperatorIdentity(ctx context.Context, identity string) error
	MCPRegistry(ctx context.Context) (map[string]json.RawMessage, error)
	SetMCPServer(ctx context.Context, name string, config json.RawMessage) error
	DeleteMCPServer(ctx context.Context, name string) error
	UpdatePhase(ctx context.Context, phase string) error
	WriteMemoryValue(ctx context.Context, title, text string, tags []string) (interface{}, error)
	MemoryIndexValue(ctx context.Context) (interface{}, error)
	GetMemoryValue(ctx context.Context, author, id string) (interface{}, error)
	MemoryContext(ctx context.Context, limit int) (string, error)
	FleetContext(ctx context.Context, memLimit int, cwd string) (string, error)
	EffectivePolicyValue(ctx context.Context) (interface{}, error)
	SpawnAllowed(ctx context.Context) (bool, string)
}

// Server wires the hub, session metadata, fleet brain, and HTTP routes.
type Server struct {
	cfg      config.Config
	hub      *hub.Hub
	store    *metaStore
	fleet    Fleet
	spawner  spawn.Spawner
	secrets  *secret.Store
	upgrader websocket.Upgrader
	// reloadSecrets re-reads the brain and re-applies env-based creds (git/gh,
	// flyctl) in place; wired by main (which owns setupGitHubAuth). nil = no-op.
	reloadSecrets func()
	// regenerateMCP recomposes mcp.json from the built-ins + brain registry and
	// returns its path; wired by main (which owns the setup funcs). nil = no-op.
	regenerateMCP func() (string, error)
	// routines is the per-sprite scheduled-tasks service; nil when routines are
	// disabled. Wired by main after New via SetRoutines.
	routines Routines
	// brain is the fleet object store, used to back up this sprite's transcripts and
	// to serve a dead sprite's backed-up chats. Wired by main via SetBrain (nil = off).
	brain transcriptBrain
}

// transcriptBrain is the brain subset the transcript backup + recovery read-path need.
// Declared here (not imported from internal/fleet) so any value with these methods —
// e.g. fleet.Brain — satisfies it structurally without a package dependency.
type transcriptBrain interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
}

// SetRoutines wires the scheduled-tasks (Routines) service; enables the /api/tasks
// endpoints and the standing-context injection in FleetContext. Set once, after New.
func (s *Server) SetRoutines(r Routines) { s.routines = r }

// SetRegenerateMCP wires the mcp.json regenerator (main owns the compose logic).
func (s *Server) SetRegenerateMCP(fn func() (string, error)) { s.regenerateMCP = fn }

// SetReloadSecrets registers the in-process secret re-apply hook used by
// POST /api/fleet/reload-secrets. Set once, after New.
func (s *Server) SetReloadSecrets(fn func()) { s.reloadSecrets = fn }

// SetBrain wires the fleet object store for transcript backup + recovery. Set once,
// after New, before StartTranscriptBackup. fleet.Brain satisfies transcriptBrain.
func (s *Server) SetBrain(b transcriptBrain) { s.brain = b }

// StartTranscriptBackup launches the periodic transcript→brain mirror (a no-op when
// backup is disabled or no brain is wired). Scratch chats opt out via metaStore.
func (s *Server) StartTranscriptBackup(ctx context.Context) {
	if !s.cfg.TranscriptBackup || s.brain == nil {
		return
	}
	root := filepath.Dir(s.cfg.ClaudeProjectsDir) // ~/.claude/projects (all chats' transcript dirs)
	metaPath := filepath.Join(s.cfg.WorkDir, ".sprite-agent", "sessions.json")
	sy := transcriptsync.New(s.brain, root, metaPath, s.cfg.AgentID, 0, s.store.IsBackedUp)
	go sy.Run(ctx)
}

// serveTranscripts serves a sprite's backed-up chat transcripts from the brain, so a
// dead sprite's conversations are recoverable from any live one:
//
//	GET /api/fleet/transcripts?target=<id>                → list its backed-up chats
//	GET /api/fleet/transcripts?target=<id>&session=<sid>  → download one (gunzipped .jsonl)
//
// target defaults to this sprite's own id.
func (s *Server) serveTranscripts(w http.ResponseWriter, r *http.Request) {
	if s.brain == nil {
		http.Error(w, "brain not configured", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	target := strings.TrimSpace(q.Get("target"))
	if target == "" {
		target = s.cfg.AgentID
	}
	prefix := transcriptsync.BrainPrefix + target + "/"

	if sid := strings.TrimSpace(q.Get("session")); sid != "" {
		data, err := s.brain.Get(r.Context(), prefix+sid+".jsonl.gz")
		if err != nil {
			http.Error(w, "no backup for that session", http.StatusNotFound)
			return
		}
		gzr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			http.Error(w, "corrupt backup", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Disposition", "attachment; filename=\""+sid+".jsonl\"")
		_, _ = io.Copy(w, gzr)
		return
	}

	keys, err := s.brain.List(r.Context(), prefix)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	// Enrich each backed-up chat with its name/preview/timestamps from the backed-up
	// session metadata, so an agent asked "what did we use <worker> for?" can give a
	// concise overview without downloading every transcript (it pulls a specific one
	// with &session=<id> for detail).
	meta := s.backedUpMeta(r.Context(), prefix)
	type chat struct {
		Session       string `json:"session"`
		Name          string `json:"name,omitempty"`
		LastMessage   string `json:"lastMessage,omitempty"`
		Model         string `json:"model,omitempty"`
		CreatedAt     int64  `json:"createdAt,omitempty"`
		LastMessageAt int64  `json:"lastMessageAt,omitempty"`
	}
	chats := make([]chat, 0, len(keys))
	for _, k := range keys {
		name := strings.TrimPrefix(k, prefix)
		if name == "_sessions.json.gz" || !strings.HasSuffix(name, ".jsonl.gz") {
			continue
		}
		sid := strings.TrimSuffix(name, ".jsonl.gz")
		c := chat{Session: sid}
		if m := meta[sid]; m != nil {
			c.Name, c.LastMessage, c.Model = m.Name, m.LastMessage, m.Model
			c.CreatedAt, c.LastMessageAt = m.CreatedAt, m.LastMessageAt
		}
		chats = append(chats, c)
	}
	sort.Slice(chats, func(i, j int) bool { return chats[i].LastMessageAt > chats[j].LastMessageAt })
	writeJSON(w, map[string]interface{}{"target": target, "chats": chats})
}

// backedUpMeta loads a target's backed-up session metadata (_sessions.json.gz) into a
// map by session id. Empty on any miss — the listing still works, just without names.
func (s *Server) backedUpMeta(ctx context.Context, prefix string) map[string]*SessionMeta {
	out := map[string]*SessionMeta{}
	data, err := s.brain.Get(ctx, prefix+"_sessions.json.gz")
	if err != nil {
		return out
	}
	gzr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return out
	}
	raw, err := io.ReadAll(gzr)
	if err != nil {
		return out
	}
	var list []*SessionMeta
	if json.Unmarshal(raw, &list) != nil {
		return out
	}
	for _, m := range list {
		if m != nil && m.ID != "" {
			out[m.ID] = m
		}
	}
	return out
}

// New constructs a Server. fleetSvc may be nil if no brain is configured;
// spawner is always non-nil (a stub when no sprites token is available).
func New(cfg config.Config, h *hub.Hub, fleetSvc Fleet, spawner spawn.Spawner, secrets *secret.Store) *Server {
	store := newMetaStore(filepath.Join(cfg.WorkDir, ".sprite-agent", "sessions.json"))
	// Keep the session list's preview/timestamp fresh as turns happen.
	h.SetActivityHook(func(sessionID, preview string) {
		if len(preview) > 80 {
			preview = preview[:80]
		}
		store.Touch(sessionID, preview)
	})
	return &Server{
		cfg:     cfg,
		hub:     h,
		store:   store,
		fleet:   fleetSvc,
		spawner: spawner,
		secrets: secrets,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			// permessage-deflate: the chat stream is repetitive JSON that compresses
			// ~5-10x — a large win on a bandwidth-constrained link (airplane wifi). The
			// browser negotiates it automatically.
			EnableCompression: true,
			// Same-origin in practice (served behind the sprite's private URL);
			// allow all so the PWA and reverse proxies connect cleanly.
			CheckOrigin: func(r *http.Request) bool { return true },
		},
	}
}

// Handler builds the HTTP routing mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/ws", s.serveWs)
	mux.HandleFunc("/health", s.serveHealth)
	mux.HandleFunc("/api/sessions", s.serveSessions)
	mux.HandleFunc("/api/sessions/search", s.serveSearch)
	mux.HandleFunc("/api/sessions/", s.serveSessionByID)
	mux.HandleFunc("/api/version", s.serveVersion)
	mux.HandleFunc("/api/upgrade", s.serveUpgrade)
	mux.HandleFunc("/api/fleet", s.serveFleet)
	mux.HandleFunc("/api/fleet/context", s.serveFleet)
	mux.HandleFunc("/api/fleet/spawn", s.serveSpawn)
	mux.HandleFunc("/api/fleet/dispatch", s.serveDispatch)
	mux.HandleFunc("/api/fleet/nudge", s.serveNudge)
	mux.HandleFunc("/api/fleet/status", s.serveStatus)
	mux.HandleFunc("/api/fleet/result", s.serveFleetResult)
	mux.HandleFunc("/api/fleet/pending", s.serveFleetPending)
	mux.HandleFunc("/api/fleet/update", s.serveUpdate)
	mux.HandleFunc("/api/fleet/deploy-app", s.serveDeployApp)
	mux.HandleFunc("/api/fleet/update-app", s.serveUpdateApp)
	mux.HandleFunc("/api/fleet/destroy-app", s.serveDestroyApp)
	mux.HandleFunc("/api/fleet/phase", s.servePhase)
	mux.HandleFunc("/api/fleet/destroy", s.serveDestroy)
	mux.HandleFunc("/api/fleet/set-env", s.serveSetEnv)
	mux.HandleFunc("/api/fleet/sprite-access", s.serveSpriteAccess)
	mux.HandleFunc("/api/fleet/reload-secrets", s.serveReloadSecrets)
	mux.HandleFunc("/api/fleet/update-cli", s.serveUpdateCLI)
	mux.HandleFunc("/api/fleet/transcripts", s.serveTranscripts)
	mux.HandleFunc("/api/fleet/search", s.serveFleetSearch)
	mux.HandleFunc("/api/timezone", s.serveTimezone)
	mux.HandleFunc("/api/fleet/operator", s.serveOperator)
	mux.HandleFunc("/api/memory", s.serveMemory)
	mux.HandleFunc("/api/memory/", s.serveMemoryByPath)
	mux.HandleFunc("/api/policy", s.servePolicy)
	mux.HandleFunc("/api/config", s.serveConfig)
	mux.HandleFunc("/api/upload", s.serveUpload)
	mux.HandleFunc("/api/uploads/", s.serveUploadFile)
	mux.HandleFunc("/api/env", s.serveEnv)
	mux.HandleFunc("/api/env/", s.serveEnvByName)
	mux.HandleFunc("/api/mcp", s.serveMCP)
	mux.HandleFunc("/api/mcp/refresh", s.serveMCPRefresh)
	mux.HandleFunc("/api/mcp/", s.serveMCPByName)
	mux.HandleFunc("/api/tasks", s.serveTasks)
	mux.HandleFunc("/api/tasks/", s.serveTaskByID)

	// Static PWA from the embedded FS, with index fallback for the SPA root.
	fileServer := http.FileServer(http.FS(web.FS()))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Embedded assets (go:embed) have a zero ModTime, so http.FileServer sets no
		// cache validator — browsers then cache them heuristically and show STALE UI
		// after a hot-swap deploy (a UI change doesn't appear without a hard refresh).
		// no-cache forces revalidation on every load; the assets are tiny and local,
		// so the cost is negligible and the UI is always current.
		w.Header().Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	})

	return mux
}

func (s *Server) serveWs(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session")
	if sessionID == "" {
		http.Error(w, "session parameter required", http.StatusBadRequest)
		return
	}
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade error: %v", err)
		return
	}
	// Compress writes (server→client is the heavy direction: streamed tokens + history).
	// BestSpeed keeps the CPU cost on the sprite negligible while still shrinking the
	// repetitive JSON a lot. No-op if the client didn't negotiate permessage-deflate.
	conn.EnableWriteCompression(true)
	conn.SetCompressionLevel(flate.BestSpeed)
	resume := r.URL.Query().Get("resume") == "1"
	// A fresh connect (not a reconnect) is a full page load/refresh — drop any stale
	// backlog of undelivered messages so it can't apply to a conversation the human is
	// now viewing fresh. A reconnect (resume=1, incl. a service restart) keeps flowing.
	if !resume {
		s.hub.DiscardUndeliveredPending(sessionID)
	}
	client := s.hub.NewClient(conn, sessionID, r.RemoteAddr, resume, r.URL.Query().Get("hsig"))
	s.hub.RegisterClient(client)
	go client.WritePump()
	go client.ReadPump()
}

func (s *Server) serveHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(s.hub.HealthStatus())
}

// serveSessions handles GET (list) and POST (create) of sessions.
func (s *Server) serveSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// Merge stored sessions with live hub sessions, so dispatched sessions
		// (created by InjectMessage, not POST) are visible + attachable.
		list := s.store.List()
		seen := make(map[string]bool, len(list))
		for _, m := range list {
			seen[m.ID] = true
		}
		for _, hs := range s.hub.ListSessions() {
			if seen[hs.ID] {
				continue
			}
			name := "session " + shortID(hs.ID)
			preview := ""
			if hs.Generating {
				preview = "working…"
			}
			list = append(list, &SessionMeta{ID: hs.ID, Name: name, LastMessage: preview})
		}
		writeJSON(w, list)
	case http.MethodPost:
		var body struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		meta := s.store.Create(body.Name)
		// Optional seed: plant a first user message so the new chat opens with
		// context and Claude starts on it — the path an agent uses to spin up a
		// fresh conversation on THIS sprite (a handoff / clean window) without
		// spawning a worker. Best-effort; the session still exists if it fails.
		if strings.TrimSpace(body.Message) != "" {
			if err := s.hub.InjectMessage(meta.ID, body.Message); err != nil {
				log.Printf("session %s: seed inject failed: %v", meta.ID, err)
			}
		}
		// Push the new chat to every connected client's sidebar so a session the
		// agent spins up (POST /api/sessions from within a chat) appears live —
		// no page refresh needed to see and open it.
		if data, err := json.Marshal(map[string]interface{}{"type": "session_created", "session": meta}); err == nil {
			s.hub.BroadcastAll(data)
		}
		writeJSON(w, meta)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// serveSessionByID handles DELETE /api/sessions/{id} and the v1 update-id
// endpoint (a no-op under deterministic session ids, kept for client compat).
func (s *Server) serveSessionByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(rest, "/update-id") {
		// Deterministic ids: the web id already equals the Claude id. No-op.
		w.WriteHeader(http.StatusOK)
		return
	}
	if strings.HasSuffix(rest, "/retitle") {
		s.retitle(w, r, strings.TrimSuffix(rest, "/retitle"))
		return
	}
	if strings.HasSuffix(rest, "/result") {
		s.serveSessionResult(w, r, strings.TrimSuffix(rest, "/result"))
		return
	}
	if strings.HasSuffix(rest, "/pending") {
		s.serveSessionPending(w, r, strings.TrimSuffix(rest, "/pending"))
		return
	}
	if strings.HasSuffix(rest, "/context") {
		s.serveSessionContext(w, r, strings.TrimSuffix(rest, "/context"))
		return
	}
	if i := strings.Index(rest, "/files/"); i >= 0 {
		s.serveCreatedFile(w, r, rest[:i], rest[i+len("/files/"):])
		return
	}
	id := rest
	switch r.Method {
	case http.MethodDelete:
		s.store.Delete(id)
		s.hub.RemoveSession(id) // evict from the hub so it doesn't reappear via the list merge
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch, http.MethodPut:
		var body struct {
			Name     string  `json:"name"`
			Model    *string `json:"model"`    // pointer so "" (default model) is distinguishable from absent
			Pinned   *bool   `json:"pinned"`   // pointer so false is distinguishable from absent
			NoBackup *bool   `json:"noBackup"` // pointer so false (re-enable backup) is distinguishable from absent
			LockName *bool   `json:"lockName"` // true: keep this name; auto-retitling skips the chat
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body.Name == "" && body.Model == nil && body.Pinned == nil && body.NoBackup == nil && body.LockName == nil {
			http.Error(w, "name, model, pinned, noBackup, or lockName required", http.StatusBadRequest)
			return
		}
		if body.Name != "" {
			s.store.Rename(id, body.Name)
		}
		if body.Model != nil {
			s.store.SetModel(id, *body.Model)
		}
		if body.Pinned != nil {
			s.store.SetPinned(id, *body.Pinned)
		}
		if body.NoBackup != nil {
			s.store.SetNoBackup(id, *body.NoBackup)
		}
		if body.LockName != nil {
			s.store.SetNameLocked(id, *body.LockName)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// serveFleet returns the roster (M4), or the live text context at
// /api/fleet/context (for per-turn prompt injection, P2.3). 503 with no brain.
func (s *Server) serveFleet(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/context") {
		// The UserPromptSubmit hook passes the chat's working directory so the
		// current branch's PR state can be injected (see FleetContext).
		text, err := s.fleet.FleetContext(r.Context(), 50, r.URL.Query().Get("cwd"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(text))
		return
	}
	roster, err := s.fleet.Roster(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, roster)
}

// serveVersion reports the running binary's version: the release tag (or "dev"),
// the git commit it was built from, and whether the tree was dirty. This is the
// human-meaningful counterpart to the roster's content-hash "build" — so a fleet
// running someone else's deploy can be asked "what version?" and answer precisely.
func (s *Server) serveVersion(w http.ResponseWriter, r *http.Request) {
	info := buildinfo.Get()
	writeJSON(w, map[string]any{
		"tag":         info.Tag,
		"commit":      info.Commit,
		"commit_time": info.CommitTime,
		"dirty":       info.Dirty,
		"version":     buildinfo.String(),
	})
}

// serveTimezone reports (GET) or sets (POST {"tz":"America/New_York"}) the user's
// IANA timezone, used to localize the per-turn time context. Fleet-wide (brain).
// The agent POSTs here when the user says where they are.
func (s *Server) serveTimezone(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			TZ string `json:"tz"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := s.fleet.SetTimezone(r.Context(), body.TZ); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	writeJSON(w, map[string]string{"timezone": s.fleet.Timezone(r.Context())})
}

// serveOperator reports (GET) or sets (POST {"identity":"…"}) the operator-identity
// blob: who runs this fleet and the handles they go by, so every turn's context can
// tell a worker that a Slack/GitHub/email identity IS the user, not a third party.
// Fleet-wide (brain); empty identity clears it. Personal data lives only here, never
// in source.
func (s *Server) serveOperator(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Identity string `json:"identity"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := s.fleet.SetOperatorIdentity(r.Context(), body.Identity); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	writeJSON(w, map[string]string{"operator": s.fleet.OperatorIdentity(r.Context())})
}

// serveSpawn creates another sprite running this same artifact (M4). When no
// sprites token is configured the capability is addressable but returns 501 with
// a clear reason (the live call is stubbed; the interface is built).
func (s *Server) serveSpawn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name       string            `json:"name"`
		Label      string            `json:"label"`
		NamePrefix string            `json:"name_prefix"`
		Labels     map[string]string `json:"labels"`
		Env        map[string]string `json:"env"` // extra boot env, e.g. {"SPRITE_AGENT_BOOT_UPDATE":"0"} to pin the new sprite's build
		Ref        string            `json:"ref"` // optional git ref/branch of sprite-swarm to build the new sprite from (experimental builds); staged under a ref-specific key, never the fleet artifact
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if !s.spawner.Available() {
		http.Error(w, spawn.ErrNotConfigured.Error(), http.StatusNotImplemented)
		return
	}
	// Enforce the capability policy's spawn cap (P2.5) before creating a sprite.
	if s.fleet != nil {
		if ok, reason := s.fleet.SpawnAllowed(r.Context()); !ok {
			http.Error(w, "policy: "+reason, http.StatusForbidden)
			return
		}
	}
	// A descriptive label becomes the worker name: "spawn a worker for the posthog
	// integration" -> wk-posthog-integration (deduped if taken). The prefix is added
	// server-side because the restricted spawn token caps names to it. Falls back to
	// the random wk-<hex> scheme when no explicit name and no usable label is given.
	if body.Name == "" {
		if slug := workerSlug(body.Label); slug != "" {
			body.Name = s.uniqueWorkerName("wk-" + slug)
		}
	}
	if body.Name == "" && body.NamePrefix == "" {
		body.NamePrefix = "wk-"
	}
	res, err := s.spawner.Spawn(r.Context(), spawn.Request{
		Name: body.Name, NamePrefix: body.NamePrefix, Labels: body.Labels, Env: body.Env, Ref: body.Ref,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, res)
}

// serveDispatch assigns a task to another agent (P2.1). The task is recorded in
// the brain as visible fleet state; the target polls its inbox and injects it
// into its own session. Returns the task record (incl. the session id to attach).
func (s *Server) serveDispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Target string `json:"target"`
		Task   string `json:"task"`
		Kind   string `json:"kind"` // "task" (default, execute) or "note" (informational)
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Target == "" || body.Task == "" {
		http.Error(w, "target and task are required", http.StatusBadRequest)
		return
	}
	res, err := s.fleet.Dispatch(r.Context(), body.Target, body.Task, body.Kind)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, res)
}

// serveNudge is the receiving end of a peer's direct "drain your inbox now" call
// (the fast path for dispatch). Cross-sprite it's reachable only with a Bearer
// token on the public URL; on localhost it's open. Idempotent — it just triggers
// an inbox drain — so it needs no body and no app-layer auth of its own.
func (s *Server) serveNudge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	if err := s.fleet.DrainInbox(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveStatus answers "how is <target> doing?" on demand: GET /api/fleet/status?target=<id>.
// It merges the target's roster phase/liveness with a LIVE authenticated pull of
// its /health, so an agent can report a peer's progress without attaching or
// waiting for the peer to re-publish. No target (or self) returns this agent's own
// roster view.
func (s *Server) serveStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := s.fleet.PeerStatus(r.Context(), r.URL.Query().Get("target"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, res)
}

// serveFleetResult retrieves a delegated worker's output: GET /api/fleet/result?target=<id>&session=<sid>.
// Home pulls the worker's final answer from the exact session dispatch returned —
// the worker never pushes results back. The session id is the one /api/fleet/dispatch returned.
func (s *Server) serveFleetResult(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	res, err := s.fleet.PeerResult(r.Context(), q.Get("target"), q.Get("session"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, res)
}

// serveFleetPending returns a read-only diagnostic of a session's pending/delivery queue
// on any sprite: GET /api/fleet/pending?target=<id>&session=<sid>. No target (or our own
// id) dumps this sprite's queue directly; otherwise it pulls from the peer. This is the
// lens for diagnosing a stuck conversation without rebooting it (which destroys the
// evidence) — it shows each queued message's phase and whether the clear logic matches it.
func (s *Server) serveFleetPending(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	session := q.Get("session")
	if session == "" {
		http.Error(w, "session is required", http.StatusBadRequest)
		return
	}
	target := strings.TrimSpace(q.Get("target"))
	if target == "" || target == s.cfg.AgentID {
		writeJSON(w, map[string]interface{}{"target": s.cfg.AgentID, "session": session, "pending": s.hub.PendingDump(session)})
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := s.fleet.PeerPending(r.Context(), target, session)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, res)
}

// serveSessionPending is the receiving end of a pending-queue pull: it dumps this
// session's live queue diagnostic (see Hub.PendingDump). Cross-sprite it's reachable
// only with the bearer on the public URL; on localhost it's open.
func (s *Server) serveSessionPending(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]interface{}{"session": id, "pending": s.hub.PendingDump(id)})
}

// serveDeployApp hosts a user app on a fresh, dedicated BARE sprite (no agent), so
// the app owns that sprite's http port / public URL. The worker builds the app,
// stages a tarball in the brain, and POSTs {name_prefix?, artifact_url, run, http_port}.
// Returns the created sprite (name + URL); the app comes up in the background.
func (s *Server) serveDeployApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.spawner.Available() {
		http.Error(w, "no spawn capability on this sprite", http.StatusNotImplemented)
		return
	}
	var b struct {
		Name        string `json:"name"`        // optional: exact sprite name
		NamePrefix  string `json:"name_prefix"` // optional: <prefix><random-id> when name is unset
		ArtifactURL string `json:"artifact_url"`
		Run         string `json:"run"`
		HTTPPort    int    `json:"http_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.ArtifactURL == "" || b.Run == "" || b.HTTPPort == 0 {
		http.Error(w, "artifact_url, run, and http_port are required", http.StatusBadRequest)
		return
	}
	res, err := s.spawner.DeployApp(r.Context(), spawn.DeployRequest{
		Name: b.Name, NamePrefix: b.NamePrefix, ArtifactURL: b.ArtifactURL, Run: b.Run, HTTPPort: b.HTTPPort,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, res)
}

// serveUpdateApp re-installs an app on an EXISTING bare app sprite (deploy new
// code without a new sprite or URL). POST {name, artifact_url, run, http_port}.
func (s *Server) serveUpdateApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.spawner.Available() {
		http.Error(w, "no spawn capability on this sprite", http.StatusNotImplemented)
		return
	}
	var b struct {
		Name        string `json:"name"`
		ArtifactURL string `json:"artifact_url"`
		Run         string `json:"run"`
		HTTPPort    int    `json:"http_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Name == "" || b.ArtifactURL == "" || b.Run == "" || b.HTTPPort == 0 {
		http.Error(w, "name, artifact_url, run, and http_port are required", http.StatusBadRequest)
		return
	}
	res, err := s.spawner.UpdateApp(r.Context(), b.Name, spawn.DeployRequest{
		ArtifactURL: b.ArtifactURL, Run: b.Run, HTTPPort: b.HTTPPort,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]interface{}{"updated": res.Name})
}

// serveDestroyApp tears down a bare app sprite (from deploy-app) by name. App
// sprites aren't in the roster, so /api/fleet/destroy won't touch them; this
// destroys the VM directly after confirming it exists.
func (s *Server) serveDestroyApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.spawner.Available() {
		http.Error(w, "no teardown capability on this sprite (no sprites API token)", http.StatusNotImplemented)
		return
	}
	var b struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if b.Name == s.cfg.AgentID {
		http.Error(w, "refusing to destroy self ("+b.Name+")", http.StatusConflict)
		return
	}
	exists, err := s.spawner.Exists(r.Context(), b.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !exists {
		http.Error(w, "no such sprite: "+b.Name, http.StatusNotFound)
		return
	}
	if err := s.spawner.Destroy(r.Context(), b.Name); err != nil {
		http.Error(w, "destroy failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]interface{}{"destroyed": b.Name})
}

// serveUpdate rolls out a new binary. POST /api/fleet/update with no body =
// self-update (fetch the staged binary from the brain, swap it in place, re-exec
// — the VM disk survives). With {"target":"<id>"|"all"} the caller stages its own
// binary and tells that worker / every other agent to self-update via direct
// authenticated calls. Cross-sprite it's reachable only with the bearer token.
func (s *Server) serveUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // empty body is valid: self-update

	if t := strings.TrimSpace(body.Target); t != "" {
		res, err := s.fleet.UpdateFleet(r.Context(), t)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, res)
		return
	}

	// Self-update: swap the on-disk binary from the brain, respond, then re-exec.
	s.performSelfUpdate(w, r.Context())
}

// performSelfUpdate swaps in whatever binary is currently staged at the brain's
// ArtifactKey, responds, then re-execs just after (so the caller gets its 200 before
// the process is replaced). Shared by the self-update and self-upgrade paths.
func (s *Server) performSelfUpdate(w http.ResponseWriter, ctx context.Context) {
	willUpdate, detail, err := s.fleet.PrepareSelfUpdate(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]interface{}{"updated": willUpdate, "detail": detail})
	if willUpdate {
		go func() {
			time.Sleep(300 * time.Millisecond) // let the response flush
			// Wait for the sprite to be between turns before re-execing, so a roll never
			// kills an in-flight turn (the binary is already swapped on disk; this just
			// picks the moment). Queued messages persist and replay after the exec.
			s.hub.ReexecWhenIdle(func() {
				s.hub.PrepareForReexec() // reap any straggler so it doesn't zombie / double-write across the exec
				log.Printf("self-update: %s — re-execing", detail)
				if err := s.fleet.Reexec(); err != nil {
					log.Printf("self-update: re-exec failed (%v); exiting for service restart", err)
					os.Exit(0) // boot command keeps the swapped on-disk binary
				}
			})
		}()
	}
}

// reexecOntoStaged swaps in the staged binary and re-execs, in the background —
// used after a fleet-upgrade response so THIS sprite also moves onto the release.
func (s *Server) reexecOntoStaged() {
	willUpdate, detail, err := s.fleet.PrepareSelfUpdate(context.Background())
	if err != nil || !willUpdate {
		return
	}
	time.Sleep(300 * time.Millisecond)
	// Between-turns re-exec, same as the self-update path: never interrupt a running turn.
	s.hub.ReexecWhenIdle(func() {
		s.hub.PrepareForReexec() // reap any straggler so it doesn't zombie / double-write across the exec
		log.Printf("self-upgrade: %s — re-execing", detail)
		if err := s.fleet.Reexec(); err != nil {
			log.Printf("self-upgrade: re-exec failed (%v); exiting for service restart", err)
			os.Exit(0)
		}
	})
}

// serveUpgrade checks for and applies a release upgrade. GET reports the running
// version vs the latest release (for the UI's "update available" affordance). POST
// {"target":"self"} downloads + stages the latest release binary and re-execs THIS
// sprite onto it; {"target":"fleet"} stages it and rolls every sprite (this one
// included). Unlike /api/fleet/update, the staged bytes are the downloaded release
// binary, not the caller's running build.
func (s *Server) serveUpgrade(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, s.fleet.UpgradeStatusValue(r.Context()))
	case http.MethodPost:
		var body struct {
			Target string `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch strings.TrimSpace(body.Target) {
		case "fleet":
			// Stage the release binary SYNCHRONOUSLY (fast; surfaces a download error
			// to the user), then respond and do the slow part — the peer fan-out and
			// this sprite's own re-exec — in the BACKGROUND. Doing the fan-out inside
			// the request would block past the platform's timeout and 502 the browser.
			tag, err := s.fleet.StageRelease(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			writeJSON(w, map[string]interface{}{"status": "started", "to": tag})
			go func() {
				if _, err := s.fleet.PropagateFleetUpdate(context.Background()); err != nil {
					log.Printf("fleet upgrade: propagate failed: %v", err)
				}
				s.reexecOntoStaged() // this sprite moves onto the release last
			}()
		case "self", "":
			if _, err := s.fleet.StageRelease(r.Context()); err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			s.performSelfUpdate(w, r.Context())
		default:
			http.Error(w, `target must be "self" or "fleet"`, http.StatusBadRequest)
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// serveSessionResult is the receiving end of a result pull: it returns a session's
// final assistant message (read from the transcript). Cross-sprite it's reachable
// only with the bearer on the public URL; on localhost it's open.
func (s *Server) serveSessionResult(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	text, ts, ok := s.hub.SessionResult(id)
	writeJSON(w, map[string]interface{}{
		"session":   id,
		"ready":     ok,
		"result":    text,
		"timestamp": ts,
	})
}

// servePhase records this agent's current activity (free-text, one line) in the
// brain. It's how a worker keeps peers informed without interrupting them: the
// phase shows in the roster and in every peer's injected fleet context, so when a
// human asks home "how's wk-3 doing?", home already has wk-3's latest note. This
// is a self-report on the LOCAL agent only (no target) — cross-sprite reads go
// through the brain, never a direct call.
func (s *Server) servePhase(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Phase string `json:"phase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Phase) == "" {
		http.Error(w, "phase is required", http.StatusBadRequest)
		return
	}
	if err := s.fleet.UpdatePhase(r.Context(), strings.TrimSpace(body.Phase)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveDestroy tears down a worker sprite (destroy VM + remove its brain entry).
// It honors presence (§2.4): if a human is attached to the target it refuses with
// 409 and a clear message unless {"force":true} is passed, so we never silently
// kill a session someone is actively steering. Refuses to destroy self.
func (s *Server) serveDestroy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Target string `json:"target"`
		Force  bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Target == "" {
		http.Error(w, "target is required", http.StatusBadRequest)
		return
	}
	if !s.spawner.Available() {
		http.Error(w, "no teardown capability on this sprite (no sprites API token)", http.StatusNotImplemented)
		return
	}
	if body.Target == s.cfg.AgentID {
		http.Error(w, "refusing to destroy self ("+body.Target+") — run this from another sprite", http.StatusConflict)
		return
	}
	exists, present, err := s.fleet.AgentPresent(r.Context(), body.Target)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !exists {
		http.Error(w, "no such agent in the roster: "+body.Target+
			" (if it's a bare app sprite from deploy-app, use POST /api/fleet/destroy-app instead)",
			http.StatusNotFound)
		return
	}
	if present && !body.Force {
		http.Error(w, "DEFER: a human is attached to "+body.Target+
			". Re-POST with {\"force\":true} to destroy anyway.", http.StatusConflict)
		return
	}
	if err := s.spawner.Destroy(r.Context(), body.Target); err != nil {
		http.Error(w, "destroy failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	_ = s.fleet.RemoveAgent(r.Context(), body.Target) // best-effort brain cleanup
	writeJSON(w, map[string]interface{}{"destroyed": body.Target, "forced": body.Force})
}

// serveSetEnv patches a sprite's boot env and restarts it (keeping its VM disk),
// so an already-running sprite can adopt a new posture — e.g. pin its build with
// {"env":{"SPRITE_AGENT_BOOT_UPDATE":"0"}}. Reserved bootstrap keys (id/brain/addr)
// can't be overridden. Presence-guarded like destroy since it restarts the target.
func (s *Server) serveSetEnv(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Target string            `json:"target"`
		Env    map[string]string `json:"env"`
		Force  bool              `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Target == "" || len(body.Env) == 0 {
		http.Error(w, "target and a non-empty env are required", http.StatusBadRequest)
		return
	}
	if !s.spawner.Available() {
		http.Error(w, "no spawn capability on this sprite (no sprites API token)", http.StatusNotImplemented)
		return
	}
	if body.Target == s.cfg.AgentID {
		http.Error(w, "refusing to set-env on self ("+body.Target+") — run this from another sprite", http.StatusConflict)
		return
	}
	exists, present, err := s.fleet.AgentPresent(r.Context(), body.Target)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !exists {
		http.Error(w, "no such agent in the roster: "+body.Target, http.StatusNotFound)
		return
	}
	if present && !body.Force {
		http.Error(w, "DEFER: a human is attached to "+body.Target+" (set-env restarts it). Re-POST with {\"force\":true} to proceed.", http.StatusConflict)
		return
	}
	if err := s.spawner.SetEnv(r.Context(), body.Target, body.Env); err != nil {
		http.Error(w, "set-env failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]interface{}{"updated": body.Target})
}

// serveSpriteAccess sets a sprite's URL visibility: POST /api/fleet/sprite-access
// {"target":"<name>","visibility":"public"|"private","scope":"admins"|"org_users"}.
// "public" = anyone with the URL (no login); "private" = Fly org login, scoped to
// admins (default) or any org member. Works for worker AND app sprites; it's a
// settings change (no restart), so no presence-defer. Not roster-gated, since app
// sprites aren't in the roster — an unknown name surfaces as a 502 from the API.
func (s *Server) serveSpriteAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Target     string `json:"target"`
		Visibility string `json:"visibility"`
		Scope      string `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Target == "" || body.Visibility == "" {
		http.Error(w, `target and visibility ("public" or "private") are required`, http.StatusBadRequest)
		return
	}
	if !s.spawner.Available() {
		http.Error(w, "no spawn capability on this sprite (no sprites API token)", http.StatusNotImplemented)
		return
	}
	if err := s.spawner.SetURLAccess(r.Context(), body.Target, body.Visibility, body.Scope); err != nil {
		http.Error(w, "sprite-access failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]interface{}{"target": body.Target, "visibility": body.Visibility, "scope": body.Scope})
}

// serveReloadSecrets re-reads the brain and re-applies this agent's env-based
// creds (git/gh, flyctl) IN PLACE — no restart — so newly-spawned subprocesses
// pick up a rotated token. With {"target":"<id>"|"all"} it also fans the reload
// out to that worker / every other agent. No body = just this node.
func (s *Server) serveReloadSecrets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // empty body is valid: self-reload

	// Always re-apply on this node first.
	if s.reloadSecrets != nil {
		s.reloadSecrets()
	}

	if t := strings.TrimSpace(body.Target); t != "" {
		if s.fleet == nil {
			http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
			return
		}
		res, err := s.fleet.ReloadFleet(r.Context(), t)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, res)
		return
	}
	writeJSON(w, map[string]interface{}{"reloaded": s.cfg.AgentID})
}

// serveUpdateCLI updates the Claude Code CLI the agent runs on. The CLI is installed
// outside the agent binary, so a binary roll never moves it — this is how the fleet's
// `claude` (and thus the newest model each chat can reach) is kept current.
//
//	GET  /api/fleet/update-cli                 → report this node's CLI version
//	POST /api/fleet/update-cli                 → update THIS node's CLI (background)
//	POST /api/fleet/update-cli {"target":"all"} → update this node + fan out to peers
//
// The local update runs in the BACKGROUND and the handler returns immediately: `claude
// update` can take a while, and a running turn keeps its binary regardless (only new
// spawns pick up the update), so there's nothing to wait on. Cross-sprite it's reachable
// only with the bearer token.
func (s *Server) serveUpdateCLI(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]interface{}{"id": s.cfg.AgentID, "cli": claudecli.Version(r.Context())})
		return
	case http.MethodPost:
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		Target string `json:"target"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // empty body is valid: self-update only

	before := claudecli.Version(r.Context())
	go func() {
		b, a, err := claudecli.Update(context.Background())
		switch {
		case err != nil:
			log.Printf("claude CLI update: %v (still %s)", err, b)
		case a != b:
			log.Printf("claude CLI update: %s -> %s", b, a)
		default:
			log.Printf("claude CLI update: already current (%s)", a)
		}
	}()

	resp := map[string]interface{}{"self": "updating", "cli_before": before}
	if t := strings.TrimSpace(body.Target); t != "" {
		if s.fleet == nil {
			http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
			return
		}
		res, err := s.fleet.UpdateCLIFleet(r.Context(), t)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp["fleet"] = res
	}
	writeJSON(w, resp)
}

// serveMemory: GET = the always-loaded index; POST = append a memory (P2.2).
func (s *Server) serveMemory(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		idx, err := s.fleet.MemoryIndexValue(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, idx)
	case http.MethodPost:
		var body struct {
			Title string   `json:"title"`
			Text  string   `json:"text"`
			Tags  []string `json:"tags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Text == "" {
			http.Error(w, "text is required", http.StatusBadRequest)
			return
		}
		entry, err := s.fleet.WriteMemoryValue(r.Context(), body.Title, body.Text, body.Tags)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, entry)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// serveMemoryByPath: GET /api/memory/context (text index for prompt injection)
// or GET /api/memory/{author}/{id} (full entry, on-demand retrieval).
func (s *Server) serveMemoryByPath(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/memory/")
	if rest == "context" {
		text, err := s.fleet.MemoryContext(r.Context(), 50)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(text))
		return
	}
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		http.Error(w, "want /api/memory/<author>/<id>", http.StatusBadRequest)
		return
	}
	entry, err := s.fleet.GetMemoryValue(r.Context(), parts[0], parts[1])
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, entry)
}

// servePolicy returns this agent's effective capability policy (P2.5 visibility).
// Read-only: agents never write fleet/config/* — that's human/control-plane held.
func (s *Server) servePolicy(w http.ResponseWriter, r *http.Request) {
	if s.fleet == nil {
		http.Error(w, "fleet brain not configured", http.StatusServiceUnavailable)
		return
	}
	eff, err := s.fleet.EffectivePolicyValue(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, eff)
}

// RegisterSession gives a session a readable name in the list (used when a task
// is dispatched into a worker, so the work shows up labeled + attachable).
func (s *Server) RegisterSession(id, name string) {
	s.store.EnsureNamed(id, name)
}

// DeleteSession removes a session from the list and evicts it from the hub — the same
// teardown as DELETE /api/sessions/<id>. Used by the routines scheduler to roll a
// previous run's chat away so a routine keeps just one rolling entry.
func (s *Server) DeleteSession(id string) {
	s.store.Delete(id)
	s.hub.RemoveSession(id)
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write json: %v", err)
	}
}

var _ fs.FS = web.FS()
