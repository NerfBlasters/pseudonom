// Package web serves the configuration GUI.
//
// The server is for one person on their own machine. It listens on the
// loopback interface only, and every request must carry a random token that
// is handed out in the URL printed at start-up. The token and a Host header
// check stop other websites open in the same browser from reaching the API
// (cross-site requests and DNS rebinding). Connection details typed into the
// UI are held in memory for the life of the process and are never written to
// disk or into an exported config.
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NerfBlasters/pseudonom/internal/config"
	"github.com/NerfBlasters/pseudonom/internal/engine"
	"github.com/NerfBlasters/pseudonom/internal/pipeline"
	"github.com/NerfBlasters/pseudonom/internal/store"
)

//go:embed static/index.html
var indexHTML string

// Options configure the server.
type Options struct {
	Port        int
	OpenBrowser bool
	Version     string
	// Ready, when set, receives the URL once the server is listening.
	Ready func(url string)
}

type job struct {
	Running bool             `json:"running"`
	Table   string           `json:"table"`
	Rows    int64            `json:"rows"`
	Total   int64            `json:"total"`
	Error   string           `json:"error,omitempty"`
	Report  *pipeline.Report `json:"report,omitempty"`
}

type server struct {
	token   string
	host    string
	version string
	key     []byte
	keyNote string

	mu      sync.Mutex
	srcConn *store.Conn
	src     store.Source
	job     job
}

// Serve runs the GUI until ctx is cancelled.
func Serve(ctx context.Context, opts Options) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opts.Port))
	if err != nil {
		return err
	}
	tok := make([]byte, 24)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	s := &server{token: hex.EncodeToString(tok), host: ln.Addr().String(), version: opts.Version}
	if v := os.Getenv("PSEUDONOM_KEY"); len(v) >= 16 {
		s.key, s.keyNote = []byte(v), "PSEUDONOM_KEY from your environment"
	} else {
		s.key = make([]byte, 32)
		rand.Read(s.key)
		s.keyNote = "a temporary key for this session (set PSEUDONOM_KEY before starting to match your pipeline's output)"
	}
	url := "http://" + s.host + "/?t=" + s.token
	fmt.Fprintf(os.Stderr, "pseudonom is running at:\n\n  %s\n\nIt is reachable from this machine only. Press Ctrl+C to stop.\n", url)
	if opts.Ready != nil {
		opts.Ready(url)
	}
	if opts.OpenBrowser {
		openBrowser(url)
	}
	hs := &http.Server{Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		hs.Shutdown(shut)
	}()
	if err := hs.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	s.mu.Lock()
	if s.src != nil {
		s.src.Close()
	}
	s.mu.Unlock()
	return nil
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start()
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	api := func(pattern string, h func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Pseudonom-Token")), []byte(s.token)) != 1 {
				http.Error(w, `{"error":"missing or wrong session token; reopen the link printed in the terminal"}`, http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
			out, err := h(w, r)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			json.NewEncoder(w).Encode(out)
		})
	}
	api("GET /api/meta", s.meta)
	api("GET /api/browse", s.browse)
	api("POST /api/connect", s.connect)
	api("GET /api/table", s.table)
	api("POST /api/preview", s.preview)
	api("POST /api/export", s.export)
	api("POST /api/import", s.importConfig)
	api("POST /api/run", s.run)
	api("GET /api/job", s.jobStatus)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only requests addressed to the loopback listener itself are
		// served. A page that points its own hostname at 127.0.0.1 arrives
		// with that hostname in Host and is refused.
		if r.Host != s.host && r.Host != "localhost:"+portOf(s.host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'")
		mux.ServeHTTP(w, r)
	})
}

func portOf(hostport string) string {
	_, p, _ := net.SplitHostPort(hostport)
	return p
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("t")), []byte(s.token)) != 1 {
		http.Error(w, "This page needs the full link printed in the terminal where pseudonom was started (it ends in ?t=...).", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, indexHTML)
}

func (s *server) meta(http.ResponseWriter, *http.Request) (any, error) {
	cwd, _ := os.Getwd()
	return map[string]any{
		"version":   s.version,
		"patterns":  engine.Patterns(),
		"key":       s.keyNote,
		"cwd":       cwd,
		"threshold": pipeline.AutoSelectThreshold,
		// Patterns that give the same value the same replacement in any
		// column, and so can be used on both ends of a foreign key.
		"value_only": engine.ValueOnlyPatterns(),
	}, nil
}

type entry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
	Kind string `json:"kind,omitempty"`
}

// expandHome turns a leading ~ into the user's home directory, as a shell
// would have before the path ever reached a program.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// browse lists the folders and data files at a path, so a file can be picked
// without typing all of it. The path may be unfinished: for "/data/cu" it
// lists what in /data starts with "cu". Names starting with a dot are left
// out unless hidden=1 or the unfinished part itself starts with a dot.
func (s *server) browse(_ http.ResponseWriter, r *http.Request) (any, error) {
	raw := r.URL.Query().Get("path")
	showHidden := r.URL.Query().Get("hidden") == "1"
	dir := expandHome(raw)
	if dir == "" {
		dir, _ = os.Getwd()
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	prefix := ""
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		// Not a folder: treat the last part as the start of a name.
		dir, prefix = filepath.Dir(dir), filepath.Base(dir)
		if strings.HasSuffix(raw, "/") {
			return nil, fmt.Errorf("there is no folder %s", raw)
		}
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("there is no folder %s", dir)
		}
		if os.IsPermission(err) {
			return nil, fmt.Errorf("you do not have permission to read %s", dir)
		}
		return nil, err
	}
	out := []entry{}
	hidden := 0
	for _, it := range items {
		name := it.Name()
		if prefix != "" && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(prefix)) {
			continue
		}
		isDir := it.IsDir()
		if !isDir && it.Type()&os.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(dir, name)); err == nil {
				isDir = st.IsDir()
			}
		}
		kind := store.KindFromPath(name)
		if !isDir && kind == "" {
			continue
		}
		if strings.HasPrefix(name, ".") && !showHidden && !strings.HasPrefix(prefix, ".") {
			hidden++
			continue
		}
		out = append(out, entry{Name: name, Dir: isDir, Kind: kind})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return map[string]any{"dir": dir, "parent": filepath.Dir(dir), "prefix": prefix, "entries": out, "hidden": hidden}, nil
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad request: %w", err)
	}
	return nil
}

func (s *server) connect(_ http.ResponseWriter, r *http.Request) (any, error) {
	var c store.Conn
	if err := decode(r, &c); err != nil {
		return nil, err
	}
	if config.IsFile(c.Type) && c.Path == "" {
		return nil, fmt.Errorf("choose a file")
	}
	if config.IsFile(c.Type) {
		// The page gets the full path back, so that an exported config
		// does not depend on who runs it.
		if abs, err := filepath.Abs(expandHome(c.Path)); err == nil {
			c.Path = abs
		}
		if st, err := os.Stat(c.Path); err == nil && st.IsDir() {
			return nil, fmt.Errorf("%s is a folder; choose a file inside it", c.Path)
		}
	}
	if config.IsServer(c.Type) && c.Host == "" && c.DSN == "" {
		return nil, fmt.Errorf("enter a host")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	src, err := store.OpenSource(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("could not connect: %w", err)
	}
	tables, err := src.Tables(ctx)
	if err != nil {
		src.Close()
		return nil, err
	}
	s.mu.Lock()
	if s.src != nil {
		s.src.Close()
	}
	s.src, s.srcConn = src, &c
	s.mu.Unlock()
	suggest := ""
	if config.IsFile(c.Type) {
		suggest = store.DefaultOutputPath(c.Path, c.Type)
		if c.Type == config.JSON && !src.(*store.JSONSource).Array {
			suggest = store.DefaultOutputPath(c.Path, config.JSONL)
		}
	}
	database := ""
	fks := []store.ForeignKey{}
	if ss, ok := src.(*store.SQLSource); ok {
		database, _ = ss.DatabaseName(ctx)
		if found, err := ss.ForeignKeys(ctx); err == nil && found != nil {
			fks = found
		}
		// The marker an in-place run leaves behind is not the user's data.
		kept := tables[:0]
		for _, t := range tables {
			if t != store.StateTable {
				kept = append(kept, t)
			}
		}
		tables = kept
	}
	return map[string]any{"tables": tables, "kind": src.Kind(), "suggested_output": suggest, "database": database, "foreign_keys": fks, "path": c.Path}, nil
}

func (s *server) source() (store.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.src == nil {
		return nil, fmt.Errorf("not connected to a source yet")
	}
	return s.src, nil
}

func (s *server) table(_ http.ResponseWriter, r *http.Request) (any, error) {
	src, err := s.source()
	if err != nil {
		return nil, err
	}
	name := r.URL.Query().Get("name")
	infos, err := pipeline.Inspect(r.Context(), src, name)
	if err != nil {
		return nil, err
	}
	count, _ := src.Count(r.Context(), name)
	pk := []string{}
	if ss, ok := src.(*store.SQLSource); ok {
		if keys, err := ss.PrimaryKey(r.Context(), name); err == nil && keys != nil {
			pk = keys
		}
	}
	return map[string]any{"name": name, "columns": infos, "count": count, "primary_key": pk}, nil
}

func (s *server) preview(_ http.ResponseWriter, r *http.Request) (any, error) {
	src, err := s.source()
	if err != nil {
		return nil, err
	}
	var tbl config.Table
	if err := decode(r, &tbl); err != nil {
		return nil, err
	}
	for _, c := range tbl.Columns {
		if _, ok := engine.Lookup(c.Pattern); !ok {
			return nil, fmt.Errorf("unknown pattern %q", c.Pattern)
		}
	}
	cols, before, after, err := pipeline.Preview(r.Context(), src, tbl, s.key, 8)
	if err != nil {
		return nil, err
	}
	return map[string]any{"columns": cols, "before": before, "after": after}, nil
}

func (s *server) export(_ http.ResponseWriter, r *http.Request) (any, error) {
	var cfg config.Config
	if err := decode(r, &cfg); err != nil {
		return nil, err
	}
	cfg.Version = config.Version
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	b, err := cfg.Marshal()
	if err != nil {
		return nil, err
	}
	return map[string]string{"yaml": string(b)}, nil
}

func (s *server) importConfig(_ http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		YAML string `json:"yaml"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	return config.Parse([]byte(body.YAML))
}

func (s *server) run(_ http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		Config config.Config `json:"config"`
		Output store.Conn    `json:"output"`
		DryRun bool          `json:"dry_run"`
		// Confirm is the database name the user typed to authorize an
		// in-place run.
		Confirm string `json:"confirm"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	body.Config.Version = config.Version
	if err := body.Config.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.job.Running {
		s.mu.Unlock()
		return nil, fmt.Errorf("a run is already in progress")
	}
	if s.srcConn == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("not connected to a source yet")
	}
	srcConn := *s.srcConn
	s.job = job{Running: true, Total: -1}
	s.mu.Unlock()

	out := body.Output
	out.Type = body.Config.Output.Type
	if config.IsFile(out.Type) && out.Path == "" {
		out.Path = body.Config.Output.Path
	}
	out.Path = expandHome(out.Path)
	go func() {
		rep, err := pipeline.Run(context.Background(), &body.Config, pipeline.Options{
			Key: s.key, Source: &srcConn, Output: &out, DryRun: body.DryRun,
			Target: &srcConn, ConfirmDatabase: body.Confirm,
			Getenv: func(string) string { return "" },
			Progress: func(table string, rows, total int64) {
				s.mu.Lock()
				s.job.Table, s.job.Rows, s.job.Total = table, rows, total
				s.mu.Unlock()
			},
		})
		s.mu.Lock()
		s.job.Running = false
		s.job.Report = rep
		if err != nil {
			s.job.Error = err.Error()
		} else {
			rep.Key = s.keyNote
		}
		s.mu.Unlock()
	}()
	return map[string]bool{"started": true}, nil
}

func (s *server) jobStatus(http.ResponseWriter, *http.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job, nil
}
