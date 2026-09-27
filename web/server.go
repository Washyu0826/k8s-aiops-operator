package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Server struct {
	Address string
	// Client is used for reads and is expected to bypass the informer cache
	// so the list/index views never show stale data.
	Client client.Reader
	// Writer is used for the approve/reject status transitions. It goes
	// through the cached client; Patch/Update always hit the API server
	// directly regardless of cache, so this does not reintroduce staleness.
	Writer    client.Client
	Namespace string
}

func (s *Server) NeedLeaderElection() bool { return false }

func (s *Server) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", IndexHandler(s.Client, s.Namespace))
	mux.HandleFunc("/suggestions", ListSuggestionsHandler(s.Client, s.Namespace))
	mux.HandleFunc("POST /suggestions/{name}/approve", ApproveHandler(s.Writer, s.Namespace))
	mux.HandleFunc("POST /suggestions/{name}/reject", RejectHandler(s.Writer, s.Namespace))
	server := &http.Server{
		Addr: s.Address, Handler: mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.ListenAndServe() }()
	select {
	case err := <-stopped:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}
