// Package ui serves the web dashboard. It runs on the server, bound to
// localhost, and is reached through an SSH tunnel opened by `huck ui`.
package ui

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gridcell/huck/internal/docker"
	"github.com/gridcell/huck/internal/server"
	"github.com/gridcell/huck/internal/state"
)

//go:embed templates/*.html
var templateFS embed.FS

// Ready is printed as one JSON line on stdout once the server is listening.
type Ready struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

type app struct {
	s     *server.Server
	token string
	tmpl  *template.Template
	exe   string

	mu   sync.Mutex
	jobs map[string]*job
}

type job struct {
	ID       string
	Title    string
	Back     string
	mu       sync.Mutex
	out      bytes.Buffer
	done     bool
	err      string
	started  time.Time
	finished time.Time
}

func (j *job) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.out.Write(p)
}

// Serve runs the dashboard until ctx ends or stdin closes (the SSH session ended).
func Serve(ctx context.Context, s *server.Server, listen string, stdin io.Reader) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	tok := make([]byte, 24)
	rand.Read(tok)
	exe, _ := os.Executable()
	a := &app{s: s, token: hex.EncodeToString(tok), exe: exe, jobs: map[string]*job{}}
	a.tmpl = template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html"))

	srv := &http.Server{Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		io.Copy(io.Discard, stdin) // returns when the SSH session closes
		cancel()
	}()
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		srv.Shutdown(sctx)
	}()
	json.NewEncoder(os.Stdout).Encode(Ready{Port: ln.Addr().(*net.TCPAddr).Port, Token: a.token})
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.overview)
	mux.HandleFunc("GET /env/{app}/{env}", a.envPage)
	mux.HandleFunc("GET /deploy/{id}", a.deployLog)
	mux.HandleFunc("GET /logs/{app}/{env}", a.logsPage)
	mux.HandleFunc("GET /logs/{app}/{env}/stream", a.logsStream)
	mux.HandleFunc("POST /env/{app}/{env}/{action}", a.action)
	mux.HandleFunc("GET /jobs/{id}", a.jobPage)
	mux.HandleFunc("GET /jobs/{id}/output", a.jobOutput)
	return a.guard(mux)
}

// guard checks the Host header (against DNS rebinding) and the session token.
func (a *app) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if t := r.URL.Query().Get("token"); t != "" {
			if subtle.ConstantTimeCompare([]byte(t), []byte(a.token)) == 1 {
				http.SetCookie(w, &http.Cookie{Name: "huck", Value: a.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
				http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
				return
			}
		}
		c, err := r.Cookie("huck")
		if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(a.token)) != 1 {
			http.Error(w, "unauthorized: open the dashboard with `huck ui`", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			if o := r.Header.Get("Origin"); o != "" && !strings.HasSuffix(o, "://"+r.Host) {
				http.Error(w, "bad origin", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
		next.ServeHTTP(w, r)
	})
}

func (a *app) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

type serverInfo struct {
	Version   string
	Docker    string
	DiskFree  string
	DiskTotal string
	DiskPct   int
}

func (a *app) info(ctx context.Context) serverInfo {
	si := serverInfo{}
	if v, err := a.s.Docker.Output(ctx, "version", "--format", "{{.Server.Version}}"); err == nil {
		si.Docker = v
	}
	var st syscall.Statfs_t
	if syscall.Statfs(a.s.Dir, &st) == nil {
		total := st.Blocks * uint64(st.Bsize)
		free := st.Bavail * uint64(st.Bsize)
		si.DiskTotal = human(int64(total))
		si.DiskFree = human(int64(free))
		if total > 0 {
			si.DiskPct = int(100 - free*100/total)
		}
	}
	return si
}

func (a *app) overview(w http.ResponseWriter, r *http.Request) {
	list, err := a.s.Status(r.Context(), "")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	a.render(w, "overview.html", map[string]any{"Envs": list, "Info": a.info(r.Context()), "Page": "overview"})
}

type stat struct{ CPU, Mem string }

func (a *app) stats(ctx context.Context, names []string) map[string]stat {
	out := map[string]stat{}
	if len(names) == 0 {
		return out
	}
	res, err := a.s.Docker.Output(ctx, append([]string{"stats", "--no-stream", "--format", "{{json .}}"}, names...)...)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(res, "\n") {
		var v struct{ Name, CPUPerc, MemUsage string }
		if json.Unmarshal([]byte(line), &v) == nil {
			out[v.Name] = stat{CPU: v.CPUPerc, Mem: v.MemUsage}
		}
	}
	return out
}

func (a *app) envPage(w http.ResponseWriter, r *http.Request) {
	appName, env := r.PathValue("app"), r.PathValue("env")
	list, err := a.s.Status(r.Context(), appName)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var st *server.EnvStatus
	for i := range list {
		if list[i].Env == env {
			st = &list[i]
		}
	}
	if st == nil {
		http.NotFound(w, r)
		return
	}
	e, _ := a.s.Store.GetEnv(appName, env)
	hist, _ := a.s.Store.History(appName, env, 30)
	backups, _ := a.s.Store.Backups(appName, env, "", "")
	rels, _ := a.s.Store.Releases(appName, env)
	var cnames []string
	for _, c := range st.Containers {
		if c.State == "running" {
			cnames = append(cnames, c.Name)
		}
	}
	var workers []string
	for w := range e.Spec.Workers {
		workers = append(workers, w)
	}
	a.render(w, "env.html", map[string]any{
		"S": st, "Spec": e.Spec, "History": hist, "Backups": backups, "Releases": rels,
		"Stats": a.stats(r.Context(), cnames), "Workers": workers, "Page": "env",
	})
}

func (a *app) deployLog(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	d, err := a.s.Store.GetDeploy(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(d.LogPath)
	if err != nil {
		b = []byte("(log file not found)")
	}
	a.render(w, "log.html", map[string]any{"D": d, "Log": string(b)})
}

func (a *app) logsPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, "logs.html", map[string]any{
		"App": r.PathValue("app"), "Env": r.PathValue("env"), "Worker": r.URL.Query().Get("worker"),
	})
}

// logsStream sends container logs as server-sent events.
func (a *app) logsStream(w http.ResponseWriter, r *http.Request) {
	args, err := a.s.LogsArgs(r.Context(), r.PathValue("app"), r.PathValue("env"), r.URL.Query().Get("worker"), true, 300, "")
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	cmd := exec.CommandContext(r.Context(), "docker", args...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return
	}
	go func() { cmd.Wait(); pw.Close() }()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fmt.Fprintf(w, "data: %s\n\n", sc.Text())
		flusher.Flush()
	}
}

// action starts a huck server command as a background job.
func (a *app) action(w http.ResponseWriter, r *http.Request) {
	appName, env, act := r.PathValue("app"), r.PathValue("env"), r.PathValue("action")
	base := []string{"--app", appName, "--env", env}
	var args []string
	var title string
	switch act {
	case "restart":
		args, title = append([]string{"restart"}, base...), "Restart"
	case "redeploy":
		args, title = append([]string{"redeploy", "--actor", "dashboard"}, base...), "Redeploy"
	case "rollback":
		rel := r.FormValue("release")
		args, title = append([]string{"rollback", "--actor", "dashboard", "--release", rel}, base...), "Roll back to "+rel
	case "backup":
		args, title = append([]string{"backup-create"}, base...), "Back up volumes"
	case "restore":
		id := r.FormValue("backup")
		args, title = append([]string{"backup-restore"}, append(base, id)...), "Restore backup "+id
	default:
		http.NotFound(w, r)
		return
	}
	j := &job{ID: fmt.Sprintf("%d", time.Now().UnixNano()), Title: fmt.Sprintf("%s: %s-%s", title, appName, env),
		Back: "/env/" + appName + "/" + env, started: time.Now()}
	a.mu.Lock()
	a.jobs[j.ID] = j
	a.mu.Unlock()
	go func() {
		cmd := exec.Command(a.exe, append([]string{"server"}, args...)...)
		cmd.Stdout, cmd.Stderr = j, j
		err := cmd.Run()
		j.mu.Lock()
		j.done, j.finished = true, time.Now()
		if err != nil {
			j.err = err.Error()
		}
		j.mu.Unlock()
	}()
	http.Redirect(w, r, "/jobs/"+j.ID, http.StatusSeeOther)
}

func (a *app) getJob(r *http.Request) *job {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.jobs[r.PathValue("id")]
}

func (a *app) jobPage(w http.ResponseWriter, r *http.Request) {
	j := a.getJob(r)
	if j == nil {
		http.NotFound(w, r)
		return
	}
	a.render(w, "job.html", j)
}

func (a *app) jobOutput(w http.ResponseWriter, r *http.Request) {
	j := a.getJob(r)
	if j == nil {
		http.NotFound(w, r)
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]any{"output": j.out.String(), "done": j.done, "error": j.err})
}

var funcs = template.FuncMap{
	"ago": func(t time.Time) string {
		d := time.Since(t)
		switch {
		case d < time.Minute:
			return "just now"
		case d < time.Hour:
			return fmt.Sprintf("%dm ago", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("%dh ago", int(d.Hours()))
		}
		return t.Format("2006-01-02 15:04")
	},
	"short": func(s string) string {
		if len(s) > 7 {
			return s[:7]
		}
		return s
	},
	"human": human,
	"dur":   func(d *state.Deploy) string { return d.Duration().String() },
	"role": func(c server.ContainerStatus) string {
		if c.Worker != "" {
			return "worker: " + c.Worker
		}
		return c.Role
	},
	"isRole": func(c server.ContainerStatus, role string) bool { return c.Role == role },
	"label":  func(c docker.Container, k string) string { return c.Labels[k] },
}

func human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
