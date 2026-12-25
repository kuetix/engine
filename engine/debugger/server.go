package debugger

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kuetix/engine/engine/workflow"
)

// Config describes the debug server.
type Config struct {
	Addr     string // e.g. "127.0.0.1:2345"
	Token    string // required; generated and printed when empty
	CertFile string // with KeyFile, serve HTTPS
	KeyFile  string
	Origins  []string // web origins allowed to call from a browser
	Options  Options
}

// Server is a running debug endpoint.
type Server struct {
	Debugger *Debugger
	Addr     string
	http     *http.Server
}

// Start listens on cfg.Addr and installs the debugger into the engine.
func Start(cfg Config) (*Server, error) {
	if cfg.Token == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		cfg.Token = hex.EncodeToString(b)
		fmt.Fprintf(os.Stderr, "[debugger] token: %s\n", cfg.Token)
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); cfg.CertFile == "" && !net.ParseIP(host).IsLoopback() {
		fmt.Fprintln(os.Stderr, "[debugger] WARNING: plain HTTP on a non-loopback address exposes the token and workflow data; use TLS or an SSH tunnel")
	}
	d := New(cfg.Options)
	srv := &http.Server{Handler: withCORS(d.Handler(cfg.Token), cfg.Origins), ReadHeaderTimeout: 10 * time.Second}
	workflow.SetDebugHook(d)
	go func() {
		var err error
		if cfg.CertFile != "" {
			err = srv.ServeTLS(ln, cfg.CertFile, cfg.KeyFile)
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "[debugger] %v\n", err)
			workflow.SetDebugHook(nil)
			d.Close()
		}
	}()
	fmt.Fprintf(os.Stderr, "[debugger] listening on %s\n", ln.Addr())
	return &Server{Debugger: d, Addr: ln.Addr().String(), http: srv}, nil
}

// Close stops the server and lets every paused run continue.
func (s *Server) Close() {
	workflow.SetDebugHook(nil)
	s.Debugger.Close()
	_ = s.http.Close()
}

// StartFromEnv starts a server if KUETIX_DEBUG_ADDR is set. See also
// KUETIX_DEBUG_TOKEN, KUETIX_DEBUG_STOP (pause every run at its first state),
// KUETIX_DEBUG_ON_ERROR, KUETIX_DEBUG_CERT, KUETIX_DEBUG_KEY and
// KUETIX_DEBUG_ORIGIN (comma-separated web origins).
func StartFromEnv() (stop func(), err error) {
	addr := os.Getenv("KUETIX_DEBUG_ADDR")
	envMu.Lock()
	defer envMu.Unlock()
	// Runs nest (the kue CLI is itself a workflow that runs yours): the
	// outermost one owns the server, inner ones share it.
	if addr == "" || envActive {
		return func() {}, nil
	}
	flag := func(name string) bool {
		v, _ := strconv.ParseBool(os.Getenv(name))
		return v
	}
	s, err := Start(Config{
		Addr:     addr,
		Token:    os.Getenv("KUETIX_DEBUG_TOKEN"),
		CertFile: os.Getenv("KUETIX_DEBUG_CERT"),
		KeyFile:  os.Getenv("KUETIX_DEBUG_KEY"),
		Origins:  strings.FieldsFunc(os.Getenv("KUETIX_DEBUG_ORIGIN"), func(r rune) bool { return r == ',' || r == ' ' }),
		Options:  Options{StopOnEntry: flag("KUETIX_DEBUG_STOP"), BreakOnError: flag("KUETIX_DEBUG_ON_ERROR")},
	})
	if err != nil {
		return nil, err
	}
	envActive = true
	return func() {
		envMu.Lock()
		defer envMu.Unlock()
		s.Close()
		envActive = false
	}, nil
}

var (
	envMu     sync.Mutex
	envActive bool
)

// withCORS lets the listed web origins call the API from a browser. The token
// is still required; preflight requests carry none, so they are answered here.
func withCORS(next http.Handler, origins []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && slices.Contains(origins, origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Vary", "Origin")
			if r.Method == http.MethodOptions {
				h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				h.Set("Access-Control-Allow-Private-Network", "true")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Handler is the HTTP/JSON protocol. Every request needs
// "Authorization: Bearer <token>".
//
//	GET    /state?since=N            {seq, threads}; waits up to 25s for seq != N
//	POST   /threads/{id}/{command}   continue | next | step | out | pause | kill
//	GET    /threads/{id}/variables?path=a.b&full=1
//	POST   /threads/{id}/variables   {"name": "x", "value": <json>}
//	POST   /threads/{id}/eval        {"expr": "$x > 1", "full": false}
//	GET    /breakpoints
//	POST   /breakpoints              {"workflow": "", "state": "Pay", "condition": ""}
//	DELETE /breakpoints/{id}
//	POST   /errors                   {"break": true}
//	POST   /entry                    {"stop": true}  pause new runs at once
//	POST   /detach                   drop breakpoints and resume everything
func (d *Debugger) Handler(token string) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v interface{}, err error) {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			v = map[string]string{"error": err.Error()}
		}
		if v == nil {
			v = map[string]bool{"ok": true}
		}
		_ = json.NewEncoder(w).Encode(v)
	}
	body := func(r *http.Request, v interface{}) error {
		return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
	}
	id := func(r *http.Request) int {
		n, _ := strconv.Atoi(r.PathValue("id"))
		return n
	}

	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		if since, err := strconv.Atoi(r.URL.Query().Get("since")); err == nil {
			d.Wait(since, 25*time.Second)
		}
		seq, threads := d.Threads()
		reply(w, map[string]interface{}{"seq": seq, "threads": threads}, nil)
	})
	mux.HandleFunc("POST /threads/{id}/{command}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.Command(id(r), r.PathValue("command")))
	})
	mux.HandleFunc("GET /threads/{id}/variables", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		v, err := d.Variables(id(r), q.Get("path"), q.Get("full") == "1")
		reply(w, map[string]interface{}{"value": v}, err)
	})
	mux.HandleFunc("POST /threads/{id}/variables", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name  string      `json:"name"`
			Value interface{} `json:"value"`
		}
		err := body(r, &in)
		if err == nil {
			err = d.Set(id(r), in.Name, in.Value)
		}
		reply(w, nil, err)
	})
	mux.HandleFunc("POST /threads/{id}/eval", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Expr string `json:"expr"`
			Full bool   `json:"full"`
		}
		var v interface{}
		err := body(r, &in)
		if err == nil {
			v, err = d.Eval(id(r), in.Expr, in.Full)
		}
		reply(w, map[string]interface{}{"value": v}, err)
	})
	mux.HandleFunc("GET /breakpoints", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, d.Breakpoints(), nil)
	})
	mux.HandleFunc("POST /breakpoints", func(w http.ResponseWriter, r *http.Request) {
		var in Breakpoint
		err := body(r, &in)
		if err == nil {
			in, err = d.AddBreakpoint(in)
		}
		reply(w, in, err)
	})
	mux.HandleFunc("DELETE /breakpoints/{id}", func(w http.ResponseWriter, r *http.Request) {
		d.RemoveBreakpoint(id(r))
		reply(w, nil, nil)
	})
	mux.HandleFunc("POST /errors", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Break bool `json:"break"`
		}
		err := body(r, &in)
		if err == nil {
			d.SetBreakOnError(in.Break)
		}
		reply(w, nil, err)
	})
	mux.HandleFunc("POST /entry", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Stop bool `json:"stop"`
		}
		err := body(r, &in)
		if err == nil {
			d.SetStopOnEntry(in.Stop)
		}
		reply(w, nil, err)
	})
	mux.HandleFunc("POST /detach", func(w http.ResponseWriter, _ *http.Request) {
		d.Detach()
		reply(w, nil, nil)
	})

	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		d.touch()
		mux.ServeHTTP(w, r)
	})
}
