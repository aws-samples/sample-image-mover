/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"time"

	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
	"github.com/jicowan/image-mover/internal/controller"
	"github.com/jicowan/image-mover/internal/jobsapi"
	"github.com/jicowan/image-mover/pkg/mover/dest"
	"github.com/jicowan/image-mover/pkg/mover/metrics"
	"github.com/jicowan/image-mover/pkg/mover/state"
	"github.com/jicowan/image-mover/pkg/mover/summary"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(imagemoverv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var ecrRoleName string
	var workers int
	var stateBackend, stateTable string
	var summaryBucket string
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&ecrRoleName, "ecr-role-name", "image-mover",
		"Per-account IAM role to AssumeRole into for ECR auth. Same name in every destination account.")
	flag.IntVar(&workers, "workers", 32,
		"Default size of the engine's per-run worker pool.")
	flag.StringVar(&stateBackend, "state-backend", "memory",
		"Engine state store: 'memory' (default; non-resumable across pod restarts) or 'dynamodb'.")
	flag.StringVar(&stateTable, "state-table", "image-mover-state",
		"DynamoDB table name when --state-backend=dynamodb.")
	flag.StringVar(&summaryBucket, "summary-bucket", "",
		"S3 bucket for end-of-run summary artifacts. Empty disables upload.")
	var executionMode, workerImage, pushgatewayURL, runNamespace string
	flag.StringVar(&executionMode, "execution-mode", "in-pod",
		"Execution mode: 'in-pod' (default; reconciler runs the engine in-process) or 'scaleout' "+
			"(reconciler creates a batch/v1 Job per MigrationRun and one worker pod per concurrency.workers — see PRD docs/04-prd-scale-out.md).")
	flag.StringVar(&workerImage, "worker-image", "",
		"Container image for worker pods in --execution-mode=scaleout. Required in scaleout mode. "+
			"In v1 the operator and worker share the same image; the worker entrypoint is /worker.")
	flag.StringVar(&pushgatewayURL, "pushgateway-url", "",
		"Prometheus Pushgateway base URL for worker metrics in --execution-mode=scaleout. "+
			"Empty disables push (workers' metrics are not scraped).")
	flag.StringVar(&runNamespace, "run-namespace", "image-mover",
		"Namespace where the operator creates per-run K8s Jobs and ConfigMaps in --execution-mode=scaleout.")
	var jobsAPIAddr string
	flag.StringVar(&jobsAPIAddr, "jobs-api-bind-address", ":8082",
		"Listen address for the read-only jobs API the dashboard uses to render the per-MigrationRun heatmap (PRD docs/04-prd-scale-out.md §6.11). Empty string disables the server.")
	var workerCPURequest, workerMemRequest, workerCPULimit, workerMemLimit string
	flag.StringVar(&workerCPURequest, "worker-cpu-request", "",
		"K8s resource request for worker pod CPU in --execution-mode=scaleout (e.g. \"500m\"). Empty falls back to 500m.")
	flag.StringVar(&workerMemRequest, "worker-memory-request", "",
		"K8s resource request for worker pod memory in --execution-mode=scaleout (e.g. \"256Mi\"). Empty falls back to 256Mi.")
	flag.StringVar(&workerCPULimit, "worker-cpu-limit", "",
		"K8s resource limit for worker pod CPU in --execution-mode=scaleout (e.g. \"2\"). Empty falls back to 2.")
	flag.StringVar(&workerMemLimit, "worker-memory-limit", "",
		"K8s resource limit for worker pod memory in --execution-mode=scaleout (e.g. \"1Gi\"). Bump to 2Gi or higher when copying images with layers ≥1 GiB; go-containerregistry's parallel layer-upload buffers can OOM the worker at the default 1Gi.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "c5bc3cbb.example.com",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	collectors := metrics.New()
	collectors.MustRegister(ctrlmetrics.Registry)

	tokenProvider, err := dest.NewAssumeRoleProvider(context.Background(), ecrRoleName)
	if err != nil {
		setupLog.Error(err, "build ECR token provider")
		os.Exit(1)
	}
	keychain := dest.NewKeychain(tokenProvider, 15*time.Minute)
	store, err := buildStateStore(stateBackend, stateTable)
	if err != nil {
		setupLog.Error(err, "build state store")
		os.Exit(1)
	}
	var runner controller.Runner
	switch executionMode {
	case "in-pod":
		runner = controller.NewEngineRunner(keychain, store, workers, collectors, ctrl.Log.WithName("engine"))
	case "scaleout":
		if workerImage == "" {
			setupLog.Error(fmt.Errorf("--worker-image is required in --execution-mode=scaleout"), "missing flag")
			os.Exit(1)
		}
		workerResources, err := buildWorkerResources(
			workerCPURequest, workerMemRequest, workerCPULimit, workerMemLimit,
		)
		if err != nil {
			setupLog.Error(err, "parse --worker-{cpu,memory}-{request,limit}")
			os.Exit(1)
		}
		runner = &controller.ScaleoutEngineRunner{
			Client:                   mgr.GetClient(),
			Store:                    store,
			Namespace:                runNamespace,
			WorkerImage:              workerImage,
			WorkerImagePullPolicy:    "IfNotPresent",
			WorkerServiceAccountName: "image-mover-operator", // SA reuse — same as operator (PRD §6.10/§7)
			PushgatewayURL:           pushgatewayURL,
			StateBackend:             stateBackend,
			StateTable:               stateTable,
			ECRRoleName:              ecrRoleName,
			BaseLogger:               ctrl.Log.WithName("scaleout"),
			Metrics:                  collectors,
			WorkerResources:          workerResources,
		}
	default:
		setupLog.Error(fmt.Errorf("--execution-mode must be 'in-pod' or 'scaleout', got %q", executionMode), "invalid flag")
		os.Exit(1)
	}

	uploader, err := buildSummaryUploader(summaryBucket)
	if err != nil {
		setupLog.Error(err, "build summary uploader")
		os.Exit(1)
	}

	if err := (&controller.MigrationRunReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Planner:         controller.NewKubePlanner(mgr.GetClient(), collectors),
		Runner:          runner,
		Metrics:         collectors,
		Store:           store,
		SummaryUploader: uploader,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MigrationRun")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// Read-only jobs API for the dashboard's heatmap (PRD §6.11).
	// Adding it as a manager Runnable keeps lifecycle (graceful
	// shutdown on SIGTERM) consistent with the controller. Empty
	// --jobs-api-bind-address skips the server entirely so air-gapped
	// installs without the dashboard don't have an extra listener.
	if jobsAPIAddr != "" {
		jobsServer := jobsapi.New(jobsapi.Config{
			Address: jobsAPIAddr,
			Store:   store,
			Logger:  ctrl.Log.WithName("jobs-api"),
		})
		if err := mgr.Add(jobsServer); err != nil {
			setupLog.Error(err, "unable to register jobs API server")
			os.Exit(1)
		}
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func buildSummaryUploader(bucket string) (*summary.Uploader, error) {
	if bucket == "" {
		return nil, nil
	}
	cfg, err := awsConfig.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, err
	}
	return summary.NewUploader(s3.NewFromConfig(cfg), bucket)
}

// buildWorkerResources turns four optional resource strings into a
// corev1.ResourceRequirements. Empty strings leave the corresponding
// field unset; the scaleout runner fills any unset field with its
// documented default. We use four scalar flags rather than a single
// JSON blob because Helm chart values are easier to wire that way.
func buildWorkerResources(cpuReq, memReq, cpuLim, memLim string) (corev1.ResourceRequirements, error) {
	out := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{},
		Limits:   corev1.ResourceList{},
	}
	parse := func(name, value string, list corev1.ResourceList, key corev1.ResourceName) error {
		if value == "" {
			return nil
		}
		q, err := resource.ParseQuantity(value)
		if err != nil {
			return fmt.Errorf("--%s=%q: %w", name, value, err)
		}
		list[key] = q
		return nil
	}
	if err := parse("worker-cpu-request", cpuReq, out.Requests, corev1.ResourceCPU); err != nil {
		return out, err
	}
	if err := parse("worker-memory-request", memReq, out.Requests, corev1.ResourceMemory); err != nil {
		return out, err
	}
	if err := parse("worker-cpu-limit", cpuLim, out.Limits, corev1.ResourceCPU); err != nil {
		return out, err
	}
	if err := parse("worker-memory-limit", memLim, out.Limits, corev1.ResourceMemory); err != nil {
		return out, err
	}
	return out, nil
}

func buildStateStore(backend, tableName string) (state.Store, error) {
	switch backend {
	case "memory":
		return state.NewMemory(), nil
	case "dynamodb":
		cfg, err := awsConfig.LoadDefaultConfig(context.Background())
		if err != nil {
			return nil, err
		}
		return state.NewDynamoDB(dynamodb.NewFromConfig(cfg), tableName)
	default:
		return nil, fmt.Errorf("unknown --state-backend %q", backend)
	}
}
