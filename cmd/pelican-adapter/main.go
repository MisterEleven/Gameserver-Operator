package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
	"github.com/timofeddern/gameserver/internal/pelican"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cfg.Timeout = 3 * time.Second
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	namespace, token := os.Getenv("PILOT_NAMESPACE"), os.Getenv("PELICAN_NODE_TOKEN")
	var handler http.Handler
	if raw := os.Getenv("PELICAN_PROVISIONING"); raw != "" {
		var opts pelican.PilotOptions
		if err := json.Unmarshal([]byte(raw), &opts); err != nil {
			return fmt.Errorf("read PELICAN_PROVISIONING JSON: %w", err)
		}
		var worker *pelican.Provisioner
		handler, worker, err = pelican.NewProvisioningGateway(kube, namespace, token, opts)
		if err == nil {
			go worker.Run(ctx)
		}
	} else {
		var bindings map[string]pelican.Binding
		if err := json.Unmarshal([]byte(os.Getenv("PELICAN_BINDINGS")), &bindings); err != nil {
			return fmt.Errorf("read PELICAN_BINDINGS JSON: %w", err)
		}
		handler, err = pelican.NewGateway(kube, namespace, token, bindings)
	}
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr: ":8080", Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 30 * time.Second,
	}
	result := make(chan error, 1)
	go func() { result <- server.ListenAndServe() }()
	select {
	case err := <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
	return nil
}
