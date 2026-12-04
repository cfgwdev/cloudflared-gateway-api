package main

import (
	"context"
	"log"
	"os"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/controller"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/coverage"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/cloudflare/cloudflare-go"
	"github.com/go-logr/logr"
	"github.com/go-logr/stdr"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
)

type rootCmdFlags struct {
	logger                     logr.Logger
	logLevel                   int
	cloudflareAPIToken         string
	cloudflareAccountId        string
	cloudflareDryRun           bool
	namespace                  string
	cloudflaredProtocol        string
	cloudflaredExtraArgs       []string
	cloudflaredImage           string
	cloudflaredImagePullPolicy string
	cloudflaredReplicaCount    int32
	// path to the JSON file with cloudflared pod template customization
	cloudflaredDeploymentConfig string
	clusterDomain               string
	leaderElect                 bool
	dnsCommentTemplate          string
	proxyImage                  string
	proxyReplicas               int32
	metricsBindAddress          string
	healthProbeBindAddress      string
}

// newScheme returns the scheme shared by the manager and the controllers registered on it.
func newScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := gatewayv1.Install(s); err != nil {
		return nil, err
	}
	if err := gatewayv1beta1.Install(s); err != nil {
		return nil, err
	}
	if err := cfgwv1.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

func main() {
	coverage.SetupSignalHandler()

	var rootLogger = stdr.NewWithOptions(log.New(os.Stderr, "", log.LstdFlags), stdr.Options{LogCaller: stdr.All})

	options := rootCmdFlags{
		logger:                     rootLogger.WithName("main"),
		logLevel:                   0,
		namespace:                  "default",
		cloudflaredProtocol:        "auto",
		cloudflaredImage:           "ghcr.io/cfgwdev/cloudflared-gateway-api:2026.7.3-host-metrics.1",
		cloudflaredImagePullPolicy: "IfNotPresent",
		cloudflaredReplicaCount:    1,
		clusterDomain:              "cluster.local",
		dnsCommentTemplate:         "managed by cfgw-gateway-controller, tunnel [{{.TunnelName}}]",
		proxyImage:                 "ghcr.io/cfgwdev/cfgw-proxy:dev",
		proxyReplicas:              1,
		metricsBindAddress:         ":9090",
		healthProbeBindAddress:     ":8081",
	}

	crlog.SetLogger(rootLogger.WithName("controller-runtime"))

	rootCommand := cobra.Command{
		Use: "tunnel-controller",
		RunE: func(cmd *cobra.Command, args []string) error {
			options.cloudflareAPIToken = viper.GetString("cloudflare-api-token")
			options.cloudflareAccountId = viper.GetString("cloudflare-account-id")
			options.cloudflareDryRun = viper.GetBool("cloudflare-dry-run")
			options.logLevel = viper.GetInt("log-level")
			options.namespace = viper.GetString("namespace")
			options.cloudflaredProtocol = viper.GetString("cloudflared-protocol")
			options.cloudflaredExtraArgs = viper.GetStringSlice("cloudflared-extra-args")
			options.cloudflaredImage = viper.GetString("cloudflared-image")
			options.cloudflaredImagePullPolicy = viper.GetString("cloudflared-image-pull-policy")
			options.cloudflaredReplicaCount = viper.GetInt32("cloudflared-replica-count")
			options.cloudflaredDeploymentConfig = viper.GetString("cloudflared-deployment-config")
			options.clusterDomain = viper.GetString("cluster-domain")
			options.leaderElect = viper.GetBool("leader-elect")
			options.dnsCommentTemplate = viper.GetString("dns-comment-template")
			options.proxyImage = viper.GetString("proxy-image")
			options.proxyReplicas = viper.GetInt32("proxy-replicas")
			options.metricsBindAddress = viper.GetString("metrics-bind-address")
			options.healthProbeBindAddress = viper.GetString("health-probe-bind-address")

			stdr.SetVerbosity(options.logLevel)
			logger := options.logger
			logger.Info("logging verbosity", "level", options.logLevel)

			scheme, err := newScheme()
			if err != nil {
				logger.Error(err, "unable to build scheme")
				os.Exit(1)
			}

			cfg, err := config.GetConfig()
			if err != nil {
				logger.Error(err, "unable to get kubeconfig")
				os.Exit(1)
			}

			mgr, err := manager.New(cfg, manager.Options{
				Scheme: scheme,
				// No cache scoping yet: nothing here reads Secrets. Plan 1 adds
				// it back for the per-Gateway cloudflared token Secrets.
				Metrics: metricsserver.Options{
					BindAddress: options.metricsBindAddress,
				},
				HealthProbeBindAddress:  options.healthProbeBindAddress,
				LeaderElection:          options.leaderElect,
				LeaderElectionID:        "cfgw-gateway-controller.strrl.dev",
				LeaderElectionNamespace: options.namespace,
			})
			if err != nil {
				logger.Error(err, "unable to set up manager")
				os.Exit(1)
			}

			if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
				logger.Error(err, "unable to set up health check")
				os.Exit(1)
			}
			if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
				logger.Error(err, "unable to set up ready check")
				os.Exit(1)
			}

			if err := (&gateway.GatewayClassReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
				logger.Error(err, "unable to set up gatewayclass controller")
				os.Exit(1)
			}

			// Without credentials the controller can accept GatewayClasses but
			// provision nothing, which reads as a healthy install until a user
			// wonders why no Gateway ever programs. Refuse to start instead —
			// unless the operator asked for a dry run, which exists so the data
			// plane can be exercised without a Cloudflare account.
			var provisioner gateway.CloudflareProvisioner
			if options.cloudflareDryRun {
				logger.Info("cloudflare-dry-run: no tunnel or DNS record is created; this mode is for testing the data plane only")
				provisioner = gateway.NoopProvisioner{}
			} else {
				if options.cloudflareAPIToken == "" || options.cloudflareAccountId == "" {
					logger.Error(nil, "cloudflare-api-token and cloudflare-account-id are required to provision Gateways")
					os.Exit(1)
				}

				cfClient, err := cloudflare.NewWithAPIToken(options.cloudflareAPIToken)
				if err != nil {
					logger.Error(err, "unable to build cloudflare client")
					os.Exit(1)
				}
				provisioner = gateway.NewCloudflareProvisioner(logger.WithName("cloudflare"), cfClient, options.cloudflareAccountId, options.dnsCommentTemplate)
			}

			customization, customizationHash, err := controller.LoadCloudflaredDeploymentConfig(options.cloudflaredDeploymentConfig)
			if err != nil {
				logger.Error(err, "unable to load cloudflared deployment config")
				os.Exit(1)
			}

			identity, err := clusterIdentity(mgr.GetAPIReader())
			if err != nil {
				logger.Error(err, "unable to determine the cluster identity used in remote names")
				os.Exit(1)
			}
			gateway.SetClusterIdentity(identity)

			if err := (&gateway.GatewayReconciler{
				Client:                       mgr.GetClient(),
				Provisioner:                  provisioner,
				ClusterDomain:                options.clusterDomain,
				DefaultProxyImage:            options.proxyImage,
				DefaultProxyReplicas:         options.proxyReplicas,
				CloudflaredImage:             options.cloudflaredImage,
				CloudflaredImagePullPolicy:   options.cloudflaredImagePullPolicy,
				CloudflaredProtocol:          options.cloudflaredProtocol,
				CloudflaredExtraArgs:         options.cloudflaredExtraArgs,
				CloudflaredReplicas:          options.cloudflaredReplicaCount,
				CloudflaredCustomization:     customization,
				CloudflaredCustomizationHash: customizationHash,
				Recorder:                     mgr.GetEventRecorder("gateway-controller"),
			}).SetupWithManager(mgr); err != nil {
				logger.Error(err, "unable to set up gateway controller")
				os.Exit(1)
			}

			if err := (&gateway.HTTPRouteReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
				logger.Error(err, "unable to set up httproute controller")
				os.Exit(1)
			}

			if err := (&gateway.AccessPolicyReconciler{Client: mgr.GetClient(), Provisioner: provisioner}).SetupWithManager(mgr); err != nil {
				logger.Error(err, "unable to set up accesspolicy controller")
				os.Exit(1)
			}

			if err := mgr.Add(&gateway.OrphanSweeper{
				Client:      mgr.GetClient(),
				Provisioner: provisioner,
			}); err != nil {
				logger.Error(err, "unable to add orphan sweeper")
				os.Exit(1)
			}

			logger.Info("controllers registered, starting manager")

			// controller-runtime manager would graceful shutdown with signal by itself, no need to provide context
			return mgr.Start(context.Background())
		},
	}

	rootCommand.PersistentFlags().IntVarP(&options.logLevel, "log-level", "v", options.logLevel, "numeric log level")
	rootCommand.PersistentFlags().StringVar(&options.cloudflareAPIToken, "cloudflare-api-token", options.cloudflareAPIToken, "cloudflare api token")
	rootCommand.PersistentFlags().StringVar(&options.cloudflareAccountId, "cloudflare-account-id", options.cloudflareAccountId, "cloudflare account id")
	rootCommand.PersistentFlags().BoolVar(&options.cloudflareDryRun, "cloudflare-dry-run", options.cloudflareDryRun, "provision without contacting Cloudflare; for testing the data plane, never for production")
	rootCommand.PersistentFlags().StringVar(&options.namespace, "namespace", options.namespace, "namespace to execute cloudflared connector")
	rootCommand.PersistentFlags().StringVar(&options.cloudflaredProtocol, "cloudflared-protocol", options.cloudflaredProtocol, "cloudflared protocol")
	rootCommand.PersistentFlags().StringSliceVar(&options.cloudflaredExtraArgs, "cloudflared-extra-args", options.cloudflaredExtraArgs, "extra arguments to pass to cloudflared")
	rootCommand.PersistentFlags().StringVar(&options.cloudflaredImage, "cloudflared-image", options.cloudflaredImage, "container image for the managed cloudflared connector")
	rootCommand.PersistentFlags().StringVar(&options.cloudflaredImagePullPolicy, "cloudflared-image-pull-policy", options.cloudflaredImagePullPolicy, "image pull policy for the managed cloudflared connector")
	rootCommand.PersistentFlags().Int32Var(&options.cloudflaredReplicaCount, "cloudflared-replica-count", options.cloudflaredReplicaCount, "replica count for the managed cloudflared connector")
	rootCommand.PersistentFlags().StringVar(&options.cloudflaredDeploymentConfig, "cloudflared-deployment-config", options.cloudflaredDeploymentConfig, "path to JSON file with cloudflared deployment pod template customization")
	rootCommand.PersistentFlags().StringVar(&options.clusterDomain, "cluster-domain", options.clusterDomain, "kubernetes cluster domain, used to build service FQDN (should match kubelet --cluster-domain)")
	rootCommand.PersistentFlags().BoolVar(&options.leaderElect, "leader-elect", options.leaderElect, "enable leader election for high availability")
	rootCommand.PersistentFlags().String("controller-deployment-name", "", "name of the controller Deployment, set as owner of the connector resources so garbage collection removes them on uninstall")
	rootCommand.PersistentFlags().StringVar(&options.metricsBindAddress, "metrics-bind-address", options.metricsBindAddress, "address for the metrics endpoint, set to 0 to disable")
	rootCommand.PersistentFlags().StringVar(&options.healthProbeBindAddress, "health-probe-bind-address", options.healthProbeBindAddress, "address for the healthz/readyz endpoints, set to 0 to disable")
	rootCommand.PersistentFlags().StringVar(&options.dnsCommentTemplate, "dns-comment-template", options.dnsCommentTemplate, "Go template for DNS record comments. Available variables: {{.TunnelName}}, {{.TunnelId}}, {{.Hostname}}. Set to empty string to disable. Note: Cloudflare limits comment length by plan (Free: 100, Pro/Biz/Ent: 500 chars). See https://developers.cloudflare.com/dns/manage-dns-records/reference/record-attributes/")
	rootCommand.PersistentFlags().StringVar(&options.proxyImage, "proxy-image", options.proxyImage, "container image for the per-Gateway data plane proxy")
	rootCommand.PersistentFlags().Int32Var(&options.proxyReplicas, "proxy-replicas", options.proxyReplicas, "replica count for the per-Gateway data plane proxy, overridden per GatewayClass by GatewayClassConfig")

	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	if err := viper.BindPFlags(rootCommand.PersistentFlags()); err != nil {
		log.Fatalf("failed to bind flags to viper: %v", err)
	}

	err := rootCommand.Execute()
	if err != nil {
		panic(err)
	}
}

// clusterIdentity names this installation in remote state. The kube-system
// namespace UID is unique per cluster, stable for its lifetime and needs no
// configuration; the tag derived from it is what stops two clusters sharing one
// Cloudflare account from sweeping each other's tunnels.
func clusterIdentity(reader client.Reader) (string, error) {
	namespace := &corev1.Namespace{}
	if err := reader.Get(context.Background(), types.NamespacedName{Name: metav1.NamespaceSystem}, namespace); err != nil {
		return "", errors.Wrap(err, "read the kube-system namespace")
	}
	return string(namespace.UID), nil
}
