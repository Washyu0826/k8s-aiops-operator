package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Output is what could be read from one container. Logs must already be
// redacted.
type Output struct {
	Events   string
	Logs     string
	Warnings []string
}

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
	// ReadOutput reads what a container printed, for the page; optional.
	ReadOutput func(context.Context, *corev1.Pod, string) Output
	// Model names the model that explains crashes; empty without one.
	Model string
	// VerifyTimeout is how long a rollout may take before it counts as failed.
	VerifyTimeout time.Duration
	// MemorySoak is the observation window after a memory change.
	MemorySoak time.Duration
	// Demo marks every page as showing sample data.
	Demo bool
}

func (s *Server) NeedLeaderElection() bool { return false }

func (s *Server) Start(ctx context.Context) error {
	server := &http.Server{
		Addr: s.Address, Handler: s.Handler(),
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
