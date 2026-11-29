// Kproxy es un control plane que captura el tráfico HTTP de pods de Kubernetes con mitmproxy.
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
		// Fuera del clúster (desarrollo): usar el kubeconfig local.
		restCfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
		if err != nil {
			slog.Error("no hay configuración de Kubernetes", "err", err)
			os.Exit(1)
		}
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		slog.Error("creando el cliente de Kubernetes", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store := capture.NewConfigMapStore(cs, cfg.Namespace, "kproxy-state")
	mgr := capture.NewManager(cs, cfg, store)
	if err := mgr.Load(ctx); err != nil {
		slog.Error("cargando el estado", "err", err)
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
	slog.Info("kproxy escuchando", "addr", cfg.Listen, "namespace", cfg.Namespace, "mitmImage", cfg.MitmImage)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("servidor HTTP", "err", err)
		os.Exit(1)
	}
}
