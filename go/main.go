// foldbase (Go) — the append-only event log + read models over HTTP.
// Behavior is defined by openapi.yaml and locked by conformance/run.mjs; this
// binary must green every conformance check the TS reference greens, on both
// SQLite and PostgreSQL (ADR-010).
package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"                   // "pgx" driver for database/sql
	_ "github.com/tursodatabase/libsql-client-go/libsql" // "libsql" driver (Turso / sqld, pure-Go, no CGO)
	_ "modernc.org/sqlite"

	"github.com/dotlabshq/foldbase/internal/auth"
	"github.com/dotlabshq/foldbase/internal/dialect"
	"github.com/dotlabshq/foldbase/internal/flectdb"
	"github.com/dotlabshq/foldbase/internal/fold"
	"github.com/dotlabshq/foldbase/internal/httpapi"
	"github.com/dotlabshq/foldbase/internal/obs"
	"github.com/dotlabshq/foldbase/internal/readmodel"
	"github.com/dotlabshq/foldbase/internal/store"
)

func main() {
	// Logging first, so every later line has a level and a shape (LOG_LEVEL:
	// error|warn|info|debug, LOG_FORMAT: text|json; see internal/obs).
	if note := obs.Setup(os.Stderr, os.Getenv("LOG_LEVEL"), os.Getenv("LOG_FORMAT")); note != "" {
		obs.Warnf("%s", note)
	}
	// Fail closed on auth misconfiguration BEFORE opening a database (ADR-002).
	if err := auth.AssertConfig(); err != nil {
		obs.Fatalf("boot refused: %v", err)
	}

	conn, label, err := openDB()
	if err != nil {
		obs.Fatalf("database: %v", err)
	}
	defer conn.Close()

	// Event-log schema + read-model registry (idempotent DDL on boot). The DDL
	// is the one thing that genuinely differs per dialect (autoincrement, types).
	for _, stmt := range strings.Split(conn.D.EventsSchema(), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := conn.Exec(stmt); err != nil {
			obs.Fatalf("schema: %v", err)
		}
	}
	// In-place upgrade for pre-stream_type databases. "The column is already
	// there" is the normal answer; anything else means appends would fail
	// later, so it fails the boot instead.
	if _, err := conn.Exec(store.MigrateSQL); err != nil && !dialect.IsDuplicateColumn(err) {
		obs.Fatalf("schema migration (events.stream_type): %v", err)
	}

	st := store.New(conn)
	reg := readmodel.NewRegistry(conn, conn.D)
	if err := reg.Init(); err != nil {
		obs.Fatalf("registry: %v", err)
	}
	if err := fold.Init(conn); err != nil {
		obs.Fatalf("%v", err)
	}

	app := httpapi.New(st, reg, conn)
	cfg := serveConfigFromEnv()

	port := os.Getenv("PORT")
	if port == "" {
		port = "3001"
	}
	names := []string{}
	for _, d := range reg.ListProjections() {
		names = append(names, d.Name)
	}
	obs.Infof("Listening on port %s", port)
	obs.Infof("Auth mode: %s (tokens: %s)", auth.CurrentMode(), auth.TokenKinds())
	if w := auth.DeprecationWarning(); w != "" {
		obs.Warnf("%s", w)
	}
	obs.Infof("Database: %s (%s)", label, conn.D)
	obs.Infof("Projections: %s", strings.Join(names, ", "))

	obs.Infof("Limits: append body %d bytes, write timeout %s, shutdown grace %s",
		app.MaxBody(), cfg.writeTimeout, cfg.shutdownTimeout)

	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		obs.Fatalf("serve: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := serve(ctx, ln, app, app.Drain, cfg); err != nil {
		obs.Errorf("serve: %v", err)
		conn.Close()
		os.Exit(1)
	}
	obs.Infof("stopped")
}

// serveConfig holds the server's time limits. A zero duration means none.
type serveConfig struct {
	readHeaderTimeout time.Duration // the request line and headers
	readTimeout       time.Duration // the whole request, body included
	writeTimeout      time.Duration // from the end of the headers to the end of the response
	idleTimeout       time.Duration // a keep-alive connection between requests
	shutdownTimeout   time.Duration // how long a shutdown waits for requests in flight
}

// serveConfigFromEnv: the read and idle limits are fixed; the write timeout
// (HTTP_WRITE_TIMEOUT) and the shutdown grace (SHUTDOWN_TIMEOUT) are seconds
// from the environment. The grace defaults to 8 s, under docker's 10 s between
// SIGTERM and SIGKILL.
func serveConfigFromEnv() serveConfig {
	return serveConfig{
		readHeaderTimeout: 10 * time.Second,
		readTimeout:       30 * time.Second,
		idleTimeout:       120 * time.Second,
		writeTimeout:      envSeconds("HTTP_WRITE_TIMEOUT", 60),
		shutdownTimeout:   envSeconds("SHUTDOWN_TIMEOUT", 8),
	}
}

// envSeconds reads a whole number of seconds; unset, empty or not a number is
// the default, and 0 means no limit.
func envSeconds(name string, def int) time.Duration {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return time.Duration(def) * time.Second
}

// serve answers requests on ln until ctx ends (SIGTERM), then shuts down:
// no new connections, drain() ends the open streams, requests in flight get
// cfg.shutdownTimeout to finish. An append in flight completes its fold. A
// background rebuild is not waited for: its view stays marked stale and the
// next boot rebuilds it (ADR-016).
func serve(ctx context.Context, ln net.Listener, h http.Handler, drain func(), cfg serveConfig) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: cfg.readHeaderTimeout,
		ReadTimeout:       cfg.readTimeout,
		WriteTimeout:      cfg.writeTimeout,
		IdleTimeout:       cfg.idleTimeout,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	obs.Infof("shutting down (up to %s for requests in flight)", cfg.shutdownTimeout)
	drain()
	sctx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		srv.Close() // the grace is over: cut what is left
		return fmt.Errorf("shutdown: requests still in flight after %s: %w", cfg.shutdownTimeout, err)
	}
	return nil
}

// openDB resolves DB_URL to a dialect-aware Conn:
//
//	postgres:// | postgresql://                 → PostgreSQL (pgx)
//	libsql:// | ws(s):// | http(s)://            → Turso / sqld remote (libsql, Hrana; pure-Go)
//	:memory: | file:<path>                       → embedded SQLite (modernc, CGO-free)
//	flect://<binding>                            → a Flect database binding, resolved
//	                                               through the broker and renewed (libsql)
//
// libsql speaks the SQLite dialect end-to-end (same SQL, LastInsertId, PRAGMA),
// so a remote sqld is just the SQLite dialect over the network.
func openDB() (*dialect.Conn, string, error) {
	url := os.Getenv("DB_URL")
	if url == "" {
		url = ":memory:"
	}

	switch {
	case strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://"):
		db, err := sql.Open("pgx", url)
		if err != nil {
			return nil, "", err
		}
		if err := db.Ping(); err != nil {
			return nil, "", fmt.Errorf("postgres: %w", err)
		}
		return dialect.New(db, dialect.Dialect{Kind: dialect.Postgres}), redact(url), nil

	case isLibsqlURL(url):
		db, err := sql.Open("libsql", url)
		if err != nil {
			return nil, "", err
		}
		if err := db.Ping(); err != nil {
			return nil, "", fmt.Errorf("libsql: %w", err)
		}
		return dialect.New(db, dialect.Dialect{Kind: dialect.SQLite}), redact(url), nil

	case strings.HasPrefix(url, "flect://"):
		binding, err := flectdb.Binding(url)
		if err != nil {
			return nil, "", err
		}
		cfg, err := flectdb.ConfigFromEnv()
		if err != nil {
			return nil, "", err
		}
		db, err := flectdb.Open(context.Background(), binding, cfg)
		if err != nil {
			return nil, "", err
		}
		if err := db.Ping(); err != nil {
			return nil, "", fmt.Errorf("flect binding %q: %w", binding, err)
		}
		return dialect.New(db, dialect.Dialect{Kind: dialect.SQLite}), url + " via " + cfg.BrokerURL, nil

	case url == ":memory:":
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			return nil, "", err
		}
		// One shared connection keeps the in-memory DB alive and single-writer.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(0)
		return dialect.New(db, dialect.Dialect{Kind: dialect.SQLite}), ":memory:", nil

	case strings.HasPrefix(url, "file:"):
		path := url[len("file:"):]
		if dir := filepath.Dir(path); dir != "" {
			_ = os.MkdirAll(dir, 0o755)
		}
		db, err := sql.Open("sqlite", dialect.SQLiteDSN(path))
		if err != nil {
			return nil, "", err
		}
		db.SetMaxOpenConns(1) // SQLite: single writer
		return dialect.New(db, dialect.Dialect{Kind: dialect.SQLite}), url, nil

	default:
		return nil, "", fmt.Errorf("unsupported DB_URL %q (postgres://, libsql://, http(s)://, ws(s)://, flect://<binding>, file:, or :memory:)", url)
	}
}

// isLibsqlURL reports whether DB_URL names a Turso/sqld remote. These schemes
// are unambiguous for a database url (postgres uses postgres://, embedded
// SQLite uses file:/:memory:), so an http:// DB_URL can only mean a sqld HTTP
// endpoint.
func isLibsqlURL(u string) bool {
	for _, p := range []string{"libsql://", "wss://", "ws://", "https://", "http://"} {
		if strings.HasPrefix(u, p) {
			return true
		}
	}
	return false
}

// redact hides the password / auth token in a database URL for logging.
func redact(url string) string {
	if i := strings.Index(url, "authToken="); i >= 0 {
		end := strings.IndexAny(url[i:], "&")
		if end < 0 {
			url = url[:i] + "authToken=***"
		} else {
			url = url[:i] + "authToken=***" + url[i+end:]
		}
	}
	if at := strings.LastIndex(url, "@"); at > 0 {
		if slash := strings.Index(url, "://"); slash > 0 {
			return url[:slash+3] + "***@" + url[at+1:]
		}
	}
	return url
}
