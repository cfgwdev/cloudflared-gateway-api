// Command proxy is the in-cluster data plane of one Gateway. It watches the
// RouteTable its Gateway compiled and serves HTTP accordingly; it never reads
// Gateway API objects and never decides whether a route is accepted.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/dataplane"
	"k8s.io/apimachinery/pkg/runtime"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	var (
		namespace  = flag.String("route-table-namespace", "", "namespace of the RouteTable this proxy serves")
		tableName  = flag.String("route-table-name", "", "name of the RouteTable this proxy serves")
		listenAddr = flag.String("listen", ":8080", "address the proxy listens on")
		adminAddr  = flag.String("metrics", ":8081", "address serving /healthz, /readyz and /metrics")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *namespace == "" || *tableName == "" {
		logger.Error("both --route-table-namespace and --route-table-name are required")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store := dataplane.NewStore()

	if err := watchRouteTable(ctx, logger, store, *namespace, *tableName); err != nil {
		logger.Error("unable to watch the route table", "error", err)
		os.Exit(1)
	}

	proxyServer := &http.Server{
		Addr:              *listenAddr,
		Handler:           dataplane.NewHandler(store),
		ReadHeaderTimeout: 10 * time.Second,
	}
	adminServer := &http.Server{
		Addr:              *adminAddr,
		Handler:           adminHandler(store, logger),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("proxy listening", "address", *listenAddr, "route-table", *tableName)
		if err := proxyServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("proxy server stopped", "error", err)
			stop()
		}
	}()
	go func() {
		if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin server stopped", "error", err)
			stop()
		}
	}()

	<-ctx.Done()

	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = proxyServer.Shutdown(shutdown)
	_ = adminServer.Shutdown(shutdown)
	logger.Info("proxy stopped")
}

// watchRouteTable follows the single RouteTable this proxy serves and publishes
// every version of it. A table that cannot be compiled leaves the previous one in
// place, so a bad update never wipes a working data plane.
func watchRouteTable(ctx context.Context, logger *slog.Logger, store *dataplane.Store, namespace string, name string) error {
	scheme := runtime.NewScheme()
	if err := cfgwv1.AddToScheme(scheme); err != nil {
		return err
	}

	config, err := ctrl.GetConfig()
	if err != nil {
		return err
	}

	resourceCache, err := cache.New(config, cache.Options{
		Scheme:            scheme,
		DefaultNamespaces: map[string]cache.Config{namespace: {}},
	})
	if err != nil {
		return err
	}
	go func() {
		if err := resourceCache.Start(ctx); err != nil {
			logger.Error("route table cache stopped", "error", err)
		}
	}()

	informer, err := resourceCache.GetInformer(ctx, &cfgwv1.RouteTable{})
	if err != nil {
		return err
	}

	publish := func(obj client.Object) {
		table, ok := obj.(*cfgwv1.RouteTable)
		if !ok || table.Name != name {
			return
		}
		if err := store.Swap(&table.Spec); err != nil {
			logger.Error("ignoring an unusable route table", "error", err, "route-table", table.Name)
			return
		}
		logger.Info("route table applied", "rules", len(table.Spec.Rules), "generation", table.Generation)
	}

	_, err = informer.AddEventHandler(newEventHandler(publish, func() {
		// A deleted table means this Gateway serves nothing; failing closed is
		// what keeps the proxy from answering with a stale route.
		if err := store.Swap(nil); err != nil {
			logger.Error("unable to clear the route table", "error", err)
			return
		}
		logger.Info("route table deleted, serving nothing")
	}))
	return err
}

// newEventHandler adapts the informer callbacks to the two transitions the proxy
// cares about: a table that exists, and one that is gone.
func newEventHandler(publish func(client.Object), onDelete func()) toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if object, ok := obj.(client.Object); ok {
				publish(object)
			}
		},
		UpdateFunc: func(_, obj any) {
			if object, ok := obj.(client.Object); ok {
				publish(object)
			}
		},
		DeleteFunc: func(any) {
			onDelete()
		},
	}
}

func adminHandler(store *dataplane.Store, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !store.Applied() {
			http.Error(w, "no route table applied yet", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("# no proxy metrics yet\n"))
	})
	return mux
}
