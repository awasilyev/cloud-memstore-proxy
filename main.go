package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/awasilyev/cloud-memstore-proxy/pkg/config"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/discovery"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/health"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/logger"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/metadata"
	"github.com/awasilyev/cloud-memstore-proxy/pkg/proxy"
)

func main() {
	// Parse configuration from flags and environment variables
	cfg := config.NewConfig()

	var instanceType string
	flag.StringVar(&cfg.InstanceName, "instance", os.Getenv("INSTANCE_NAME"), "Instance name (format: projects/PROJECT_ID/locations/LOCATION/instances/INSTANCE_ID)")
	flag.StringVar(&instanceType, "type", getEnvOrDefault("INSTANCE_TYPE", "valkey"), "Instance type: 'valkey' or 'redis'")
	flag.StringVar(&cfg.LocalAddr, "local-addr", getEnvOrDefault("LOCAL_ADDR", "127.0.0.1"), "Local address to bind to")
	flag.IntVar(&cfg.StartPort, "start-port", getEnvOrDefaultInt("START_PORT", 6379), "Starting port number for the first endpoint")
	flag.IntVar(&cfg.HealthPort, "health-port", getEnvOrDefaultInt("HEALTH_PORT", 8080), "Health check HTTP server port")
	flag.IntVar(&cfg.APITimeout, "api-timeout", getEnvOrDefaultInt("API_TIMEOUT", 30), "Timeout for GCP API calls in seconds")
	flag.DurationVar(&cfg.RefreshWait, "refresh-wait", getEnvOrDefaultDuration("REFRESH_WAIT", time.Second), "Maximum topology recovery wait before TRYAGAIN (0 disables waiting)")
	flag.BoolVar(&cfg.TLSSkipVerify, "tls-skip-verify", getEnvOrDefaultBool("TLS_SKIP_VERIFY", false), "Skip TLS certificate verification (insecure; by default the instance CA from the Memorystore API is verified)")
	flag.BoolVar(&cfg.Verbose, "verbose", getEnvOrDefaultBool("VERBOSE", false), "Enable verbose logging")
	flag.BoolVar(&cfg.Tracing, "tracing", getEnvOrDefaultBool("TRACING", false), "Enable tracing mode to log all Redis protocol commands")
	flag.Parse()

	// Set instance type
	cfg.InstanceType = config.InstanceType(strings.ToLower(instanceType))

	// Validate configuration
	if cfg.InstanceName == "" {
		logger.Fatal("Instance name is required. Set via -instance flag or VALKEY_INSTANCE_NAME env variable")
	}
	if cfg.RefreshWait < 0 {
		logger.Fatal("refresh-wait must not be negative")
	}

	logger.Init(cfg.Verbose)
	logger.SetTracing(cfg.Tracing)
	logger.Info(fmt.Sprintf("Starting Cloud Memstore Proxy for %s...", cfg.InstanceType))
	if cfg.Tracing {
		logger.Info("Tracing mode enabled - all Redis protocol commands will be logged")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start health check server
	healthServer := health.NewServer(cfg.HealthPort)
	if err := healthServer.Start(); err != nil {
		logger.Fatal(fmt.Sprintf("Failed to start health server: %v", err))
	}
	defer healthServer.Stop()

	// Resolve instance name (convert short name to full path if needed)
	resolvedInstanceName, err := resolveInstanceName(ctx, cfg.InstanceName)
	if err != nil {
		logger.Fatal(fmt.Sprintf("Failed to resolve instance name: %v", err))
	}

	if resolvedInstanceName != cfg.InstanceName {
		logger.Info(fmt.Sprintf("Resolved instance: %s -> %s", cfg.InstanceName, resolvedInstanceName))
	}

	logger.Info(fmt.Sprintf("Instance: %s", resolvedInstanceName))
	logger.Info(fmt.Sprintf("Local address: %s", cfg.LocalAddr))

	// Discover instance endpoints and configuration based on type
	logger.Info(fmt.Sprintf("Discovering %s instance configuration...", cfg.InstanceType))
	logger.Info(fmt.Sprintf("API timeout: %ds", cfg.APITimeout))
	discoverer := discovery.NewGCPDiscoverer(cfg.APITimeout)

	var instanceInfo *discovery.InstanceInfo

	switch cfg.InstanceType {
	case config.InstanceTypeRedis:
		instanceInfo, err = discoverer.DiscoverRedisInstance(ctx, resolvedInstanceName)
	case config.InstanceTypeValkey:
		instanceInfo, err = discoverer.DiscoverInstance(ctx, resolvedInstanceName)
	default:
		logger.Fatal(fmt.Sprintf("Unknown instance type: %s (must be 'valkey' or 'redis')", cfg.InstanceType))
	}

	if err != nil {
		logger.Fatal(fmt.Sprintf("Failed to discover instance: %v", err))
	}

	if len(instanceInfo.Endpoints) == 0 {
		logger.Fatal("No endpoints found for the instance")
	}

	logger.Info("Instance configuration:")
	logger.Info(fmt.Sprintf("  Transit Encryption: %s", instanceInfo.TransitEncryptionMode))
	logger.Info(fmt.Sprintf("  Authorization Mode: %s", instanceInfo.AuthorizationMode))
	logger.Info(fmt.Sprintf("  TLS Required: %v", instanceInfo.RequiresTLS))
	logger.Info(fmt.Sprintf("  Endpoints: %d", len(instanceInfo.Endpoints)))

	for i, ep := range instanceInfo.Endpoints {
		logger.Info(fmt.Sprintf("    %d. %s:%d (%s)", i+1, ep.Host, ep.Port, ep.Type))
	}

	// Start proxy servers for each endpoint
	proxyManager := proxy.NewManager(cfg)

	// Set authorization mode from discovery
	proxyManager.SetAuthorizationMode(instanceInfo.AuthorizationMode)
	// Only Valkey cluster-mode instances need topology discovery and response rewriting.
	isCluster := cfg.InstanceType != config.InstanceTypeRedis && instanceInfo.ClusterMode && instanceInfo.AuthorizationMode == "IAM_AUTH"
	proxyManager.SetClusterMode(isCluster)

	// Configure TLS if required
	if instanceInfo.RequiresTLS {
		logger.Info("Configuring TLS...")
		if err := proxyManager.SetTLSConfig(instanceInfo.CACertificate, instanceInfo.PerInstanceCA, cfg.TLSSkipVerify); err != nil {
			logger.Fatal(fmt.Sprintf("Failed to configure TLS: %v", err))
		}
		logger.Info("TLS configuration complete")
	}

	// Configure password auth for Redis instances
	if instanceInfo.AuthPassword != "" {
		proxyManager.SetAuthPassword(instanceInfo.AuthPassword)
	}

	for i, endpoint := range instanceInfo.Endpoints {
		localPort := cfg.StartPort + i
		if err := proxyManager.AddProxy(ctx, endpoint, localPort); err != nil {
			logger.Fatal(fmt.Sprintf("Failed to start proxy for %s:%d: %v", endpoint.Host, endpoint.Port, err))
		}
		tlsStatus := "plaintext"
		if instanceInfo.RequiresTLS {
			tlsStatus = "TLS"
		}
		logger.Info(fmt.Sprintf("Proxy listening on %s:%d -> %s:%d (%s, %s)", cfg.LocalAddr, localPort, endpoint.Host, endpoint.Port, endpoint.Type, tlsStatus))
	}

	// Discover and proxy cluster nodes if this is a cluster with IAM auth
	totalProxies := len(instanceInfo.Endpoints)
	topologyReady := true
	if isCluster {
		logger.Info("Discovering cluster topology...")
		nextPort := cfg.StartPort + len(instanceInfo.Endpoints)
		clusterNodeCount, err := proxyManager.DiscoverAndAddClusterNodes(ctx, instanceInfo.Endpoints[0], nextPort)
		if err != nil {
			logger.Error(fmt.Sprintf("Cluster discovery failed; will retry: %v", err))
			topologyReady = false
		} else if clusterNodeCount > 0 {
			logger.Info(fmt.Sprintf("Cluster mode detected: created proxies for %d additional nodes", clusterNodeCount))
			totalProxies += clusterNodeCount
		} else {
			logger.Info("Single-node instance (not a cluster)")
		}
	}

	// Mark health server as ready
	if topologyReady {
		healthServer.SetReady(totalProxies)
	}
	logger.Info(fmt.Sprintf("Proxies configured (topology ready: %v). Health endpoints: http://localhost:%d/livez, /readyz, /status", topologyReady, cfg.HealthPort))

	// Wait for termination signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	// The recovery worker is idle until an error; failed discovery keeps retrying without traffic.
	refresh := func(workerCtx context.Context) error {
		refreshCtx, refreshCancel := context.WithTimeout(workerCtx, time.Duration(cfg.APITimeout)*time.Second)
		defer refreshCancel()
		var info *discovery.InstanceInfo
		var err error
		if cfg.InstanceType == config.InstanceTypeRedis {
			info, err = discoverer.DiscoverRedisInstance(refreshCtx, resolvedInstanceName)
		} else {
			info, err = discoverer.DiscoverInstance(refreshCtx, resolvedInstanceName)
		}
		if err == nil && len(info.Endpoints) == 0 {
			err = fmt.Errorf("no endpoints found during refresh")
		}
		if err == nil && info.AuthorizationMode == "PASSWORD_AUTH" && info.AuthPassword == "" {
			err = fmt.Errorf("password authentication is required but discovery returned no password")
		}
		if err == nil && info.RequiresTLS {
			err = proxyManager.SetTLSConfig(info.CACertificate, info.PerInstanceCA, cfg.TLSSkipVerify)
		}
		if err == nil {
			proxyManager.SetAuthorizationMode(info.AuthorizationMode)
			proxyManager.SetAuthPassword(info.AuthPassword)
			proxyManager.SetClusterMode(isCluster)
			err = proxyManager.RefreshEndpoints(refreshCtx, info.Endpoints)
		}
		if err == nil && isCluster {
			_, err = proxyManager.DiscoverAndAddClusterNodes(refreshCtx, info.Endpoints[0], cfg.StartPort+len(info.Endpoints))
		}
		if err != nil {
			healthServer.SetNotReady()
			logger.Error(fmt.Sprintf("Endpoint/topology refresh failed; will retry: %v", err))
			return err
		}
		healthServer.SetReady(proxyManager.ProxyCount())
		return nil
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		proxyManager.RunRefresh(ctx, refresh)
	}()
	if !topologyReady {
		proxyManager.RequestRefresh()
	}
	<-sigChan
	cancel()
	<-workerDone

	logger.Info("Shutting down...")
	proxyManager.Shutdown()
	logger.Info("Shutdown complete")
}

func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvOrDefaultDuration(key string, defaultValue time.Duration) time.Duration {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		logger.Fatal(fmt.Sprintf("invalid %s %q: %v", key, value, err))
	}
	return duration
}

func getEnvOrDefaultBool(key string, defaultValue bool) bool {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	return value == "true" || value == "1" || value == "yes"
}

func getEnvOrDefaultInt(key string, defaultValue int) int {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	var intValue int
	if _, err := fmt.Sscanf(value, "%d", &intValue); err == nil {
		return intValue
	}
	return defaultValue
}

// resolveInstanceName converts a short instance name to full resource path if needed
func resolveInstanceName(ctx context.Context, instanceName string) (string, error) {
	// If already in full format, return as-is
	if strings.HasPrefix(instanceName, "projects/") {
		return instanceName, nil
	}

	// Short name provided - resolve using metadata
	logger.Debug("Short instance name detected, resolving from GCP metadata...")

	resolved, err := metadata.ResolveInstanceName(ctx, instanceName)
	if err != nil {
		// If we can't get metadata, provide helpful error message
		return "", fmt.Errorf("%w\n\nYou can also specify the full instance name in the format:\nprojects/PROJECT_ID/locations/LOCATION/instances/INSTANCE_ID", err)
	}

	return resolved, nil
}
