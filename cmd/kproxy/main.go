// Kproxy is a control plane that captures HTTP traffic from Kubernetes pods with mitmproxy.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/anmaso/kproxy/internal/capture"
	"github.com/anmaso/kproxy/internal/config"
	"github.com/anmaso/kproxy/internal/server"
	"github.com/anmaso/kproxy/web"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	cfg := config.FromEnv()

	restCfg, err := rest.InClusterConfig()
	if err != nil {
		// Outside the cluster (development): use the local kubeconfig.
		restCfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
		if err != nil {
			slog.Error("no Kubernetes configuration found", "err", err)
			os.Exit(1)
		}
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		slog.Error("creating Kubernetes client", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store := capture.NewConfigMapStore(cs, cfg.Namespace, "kproxy-state")
	mgr := capture.NewManager(cs, cfg, store)
	if err := mgr.Load(ctx); err != nil {
		slog.Error("loading state", "err", err)
		os.Exit(1)
	}
	go mgr.Run(ctx)

	srv := &http.Server{Addr: cfg.Listen, Handler: server.New(mgr, cs, cfg, web.FS), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("kproxy listening", "addr", cfg.Listen, "namespace", cfg.Namespace, "mitmImage", cfg.MitmImage)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("HTTP server", "err", err)
		os.Exit(1)
	}
}
