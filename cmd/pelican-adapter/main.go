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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	metricsv1 "k8s.io/metrics/pkg/client/clientset/versioned/typed/metrics/v1beta1"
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
		if err := loadFileTargets(&opts); err != nil {
			return err
		}
		logs := os.Getenv("PELICAN_CONSOLE_LOGS") == "true"
		metrics := os.Getenv("PELICAN_CONSOLE_METRICS") == "true"
		passwordsJSON := os.Getenv("PELICAN_RCON_PASSWORDS")
		if logs || metrics || passwordsJSON != "" || opts.ObservedPower {
			if (logs || metrics || passwordsJSON != "") && opts.BrowserAudience == "" {
				return errors.New("console runtime features require browser status configuration")
			}
			if err := appsv1.AddToScheme(scheme); err != nil {
				return err
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				return err
			}
		}
		if passwordsJSON != "" {
			var passwords map[string]string
			if err := json.Unmarshal([]byte(passwordsJSON), &passwords); err != nil || len(passwords) == 0 {
				return errors.New("invalid RCON credential configuration")
			}
			opts.Commands = pelican.MinecraftCommands{Client: kube, Passwords: passwords}
		}
		if logs {
			pods, err := typedcore.NewForConfig(cfg)
			if err != nil {
				return err
			}
			opts.Logs = pelican.PodLogs{Client: kube, Pods: pods}
		}
		if metrics {
			source, err := metricsv1.NewForConfig(cfg)
			if err != nil {
				return err
			}
			opts.Metrics = pelican.PodMetrics{Client: kube, Metrics: source}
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

func loadFileTargets(opts *pelican.PilotOptions) error {
	file := os.Getenv("PELICAN_FILE_TARGETS_FILE")
	if file == "" {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return errors.New("could not read file target configuration")
	}
	if err = json.Unmarshal(data, &opts.FileTargets); err != nil {
		return errors.New("invalid file target configuration")
	}
	return nil
}
