// Command netbox-mcp serves NetBox tools over MCP.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

func main() {
	stdio := flag.Bool("stdio", false, "Serve MCP over standard input and output")
	readOnly := flag.Bool("read-only", false, "Expose only read tools")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger, *stdio, *readOnly); err != nil {
		logger.Error("exiting", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, stdio, readOnly bool) error {
	cfg, err := loadConfig(os.Getenv, stdio)
	if err != nil {
		return err
	}

	nb := newNetbox(cfg.netboxURL, cfg.netboxPublicURL, cfg.netboxToken, &http.Client{Timeout: 60 * time.Second})
	server := newServer(nb, version, readOnly)
	if stdio {
		return server.Run(context.Background(), &mcp.StdioTransport{})
	}

	// Stateless sessions survive restarts and need no session affinity.
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		Logger:       logger,
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", requireBearer(cfg.authToken, mcpHandler))
	httpServer := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           logRequests(logger, mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- httpServer.Serve(ln) }()
	logger.Info("listening", "addr", ln.Addr().String(), "netbox_url", cfg.netboxURL.Redacted(), "version", version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// logRequests logs request metadata only; headers and bodies may hold tokens.
func logRequests(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration", time.Since(start))
	})
}
