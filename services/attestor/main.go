package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/diadata.org/Spectra-interoperability/pkg/logger"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/api"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/client"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/config"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/interfaces"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/keysigner"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/metrics"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/registry"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/service"
	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/signer"
	"github.com/ethereum/go-ethereum/common"
)

func main() {
	var configPath string
	flag.StringVar(&configPath, "config", "", "Path to configuration file")
	flag.Parse()

	cfg, err := config.Init(configPath)
	if err != nil {
		logger.Fatalf("Failed to load configuration: %v", err)
	}

	// Initialize logger
	if err := logger.Init(cfg.Logging.Level); err != nil {
		logger.Warnf("Invalid log level %s, using default: %v", cfg.Logging.Level, err)
	}

	// Create dependencies
	deps, err := createDependencies(cfg)
	if err != nil {
		logger.Fatalf("Failed to create dependencies: %v", err)
	}

	// Create attestor service
	attestorService := service.NewAttestorService(
		cfg,
		deps.oracle,
		deps.registry,
		deps.signer,
		deps.metrics,
	)

	// Create API server
	apiServer := api.NewServer(cfg, attestorService)

	// Create context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	metricsServer := metrics.NewMetricsServer(cfg.Metrics.Port)

	var wg sync.WaitGroup
	errCh := make(chan error, 3)

	// Start metrics server
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := metricsServer.Start(); err != nil {
			errCh <- fmt.Errorf("metrics server error: %w", err)
		}
	}()

	// Start API server
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := apiServer.Start(); err != nil {
			errCh <- fmt.Errorf("API server error: %w", err)
		}
	}()

	// Start attestor service
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := attestorService.Start(ctx); err != nil {
			errCh <- fmt.Errorf("attestor service error: %w", err)
		}
	}()

	// Wait for shutdown signal or service error
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	logFields := map[string]interface{}{
		"symbols":                  cfg.Attestor.Symbols,
		"oracle":                   cfg.Oracle.Address,
		"oracle_client_type":       cfg.Oracle.ClientType.String(),
		"registry":                 cfg.Registry.Address,
		"polling_time":             cfg.Attestor.PollingTime.String(),
		"batch_mode":               cfg.Attestor.BatchMode,
		"mode":                     cfg.Attestor.Mode.String(),
		"deviation_trigger":        cfg.Attestor.DeviationTrigger,
		"deviation_threshold_bips": cfg.Attestor.DeviationThreshold,
		"force_update_interval":    cfg.Attestor.ForceUpdateInterval.String(),
	}

	if cfg.Attestor.Mode == config.ModeReplica {
		logFields["replica_backup_delay"] = fmt.Sprintf("%ds", cfg.Attestor.ReplicaBackupDelay)
	}

	logger.WithFields(logFields).Info("Attestor service started")

	// Wait for signal or error
	select {
	case sig := <-sigCh:
		logger.WithField("signal", sig).Info("Received shutdown signal, exiting gracefully...")
	case err := <-errCh:
		logger.WithError(err).Error("Service error occurred, shutting down...")
	}

	// Cancel context to stop services
	cancel()

	// Create shutdown context with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	// Stop services gracefully with timeout
	logger.Info("Stopping services...")

	if err := attestorService.Stop(); err != nil {
		logger.Errorf("Error stopping attestor service: %v", err)
	}

	if err := apiServer.Stop(); err != nil {
		logger.Errorf("Error stopping API server: %v", err)
	}

	if err := metricsServer.Stop(shutdownCtx); err != nil {
		logger.Errorf("Error stopping metrics server: %v", err)
	}

	// Close client connections
	if oracleClient, ok := deps.oracle.(*client.GuardedOracleClient); ok {
		oracleClient.Close()
	}
	if deps.registry != nil {
		deps.registry.Close()
	}
	// deps.signer is stored as interfaces.IntentSigner, which does not declare
	// Close(); type-assert to close the RPC client it owns internally.
	if closer, ok := deps.signer.(interface{ Close() }); ok {
		closer.Close()
	}
	if deps.intentSigner != nil {
		if err := deps.intentSigner.Close(); err != nil {
			logger.Errorf("Error closing intent signer: %v", err)
		}
	}
	// txSigner falls back to the same instance as intentSigner when
	// tx_signer is unconfigured; skip closing it twice.
	if deps.txSigner != nil && deps.txSigner != deps.intentSigner {
		if err := deps.txSigner.Close(); err != nil {
			logger.Errorf("Error closing tx signer: %v", err)
		}
	}

	// Wait for all goroutines to finish with timeout
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		logger.Info("All services stopped gracefully")
	case <-shutdownCtx.Done():
		logger.Warn("Shutdown timeout exceeded, forcing exit")
	}

	logger.Info("Shutdown complete")
}

// fetchAndLogDIAOracleConfig fetches threshold, window size, and price methodology
// from a DIAOracleV2 contract at service startup. Returns the fetched price methodology
// address and window size so they can be stored in config as defaults for custom assets.
func fetchAndLogDIAOracleConfig(ctx context.Context, diaV2Client *client.DIAOracleV2Client) (common.Address, int, error) {
	threshold, err := diaV2Client.GetThreshold(ctx)
	if err != nil {
		logger.WithError(err).Error("Failed to fetch threshold from DIAOracleV2")
	} else {
		logger.WithField("threshold", threshold.String()).
			Info("Retrieved threshold from DIAOracleV2")
	}

	windowSize, err := diaV2Client.GetWindowSize(ctx)
	if err != nil {
		logger.WithError(err).Error("Failed to fetch window size from DIAOracleV2")
		return common.Address{}, 0, err
	} else {
		logger.WithField("window_size", windowSize.String()).
			Info("Retrieved window size from DIAOracleV2")
	}

	priceMethodology, err := diaV2Client.GetPriceMethodology(ctx)
	if err != nil {
		logger.WithError(err).Error("Failed to fetch price methodology from DIAOracleV2")
		return common.Address{}, 0, err
	} else {
		logger.WithField("price_methodology", priceMethodology.Hex()).
			Info("Retrieved price methodology from DIAOracleV2")
	}

	return priceMethodology, int(windowSize.Int64()), nil
}

// dependencies holds all the service dependencies
type dependencies struct {
	oracle       interfaces.OracleReader
	registry     *registry.Client
	signer       interfaces.IntentSigner
	intentSigner keysigner.KeySigner
	txSigner     keysigner.KeySigner
	metrics      interfaces.MetricsCollector
}

// createDependencies creates all the service dependencies
func createDependencies(cfg *config.Config) (*dependencies, error) {
	var oracleClient interfaces.OracleReader
	var err error

	keySigner, err := keysigner.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create key signer: %w", err)
	}
	logger.WithFields(map[string]interface{}{
		"signing_backend": cfg.Attestor.SigningBackend.String(),
		"signer_address":  keySigner.Address().Hex(),
	}).Info("Intent signer initialized")

	txSigner, err := keysigner.NewTxSigner(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create tx signer: %w", err)
	}
	if txSigner != keySigner {
		logger.WithFields(map[string]interface{}{
			"signing_backend": cfg.Attestor.TxSigner.SigningBackend.String(),
			"signer_address":  txSigner.Address().Hex(),
		}).Info("Tx signer initialized")
	}

	switch cfg.Oracle.ClientType {
	case config.OracleClientTypeGuarded:
		guardedClient, err := client.NewGuardedOracleClient(
			cfg.RPC.URLs,
			cfg.Oracle.Address,
			"",
			keySigner.Address(),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create guarded oracle client: %w", err)
		}
		oracleClient = guardedClient
		logger.WithField("client_type", "guarded").Info("Using GuardedOracleClient")

		// Fetch threshold and window size from the underlying DIAOracleV2 contract
		ctx := context.Background()
		baseDiaAddr, err := guardedClient.GetBaseDIAContractAddress(ctx)
		if err != nil {
			logger.WithError(err).Error("Failed to fetch baseDIAContractAddress from GuardedOracle")
		} else {
			logger.WithField("base_dia_contract_address", baseDiaAddr.Hex()).
				Info("Retrieved base DIA contract address from GuardedOracle")

			diaV2Client, err := client.NewDIAOracleV2Client(cfg.RPC.URLs, baseDiaAddr.Hex(), "", common.Address{})
			if err != nil {
				logger.WithError(err).Error("Failed to create temporary DIAOracleV2 client for config fetch")
			} else {
				pm, ws, _ := fetchAndLogDIAOracleConfig(ctx, diaV2Client)
				cfg.Attestor.FetchedPriceMethodology = pm.Hex()
				cfg.Attestor.FetchedWindowSize = ws
				diaV2Client.Close()
			}
		}

	case config.OracleClientTypeDIAV2:
		diaV2Client, err := client.NewDIAOracleV2Client(
			cfg.RPC.URLs,
			cfg.Oracle.Address,
			"",
			keySigner.Address(),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create DIAOracleV2 client: %w", err)
		}
		oracleClient = diaV2Client
		logger.WithField("client_type", "dia_v2").Info("Using DIAOracleV2Client")

		// Fetch threshold and window size directly from the DIAOracleV2 contract
		ctx := context.Background()
		pm, ws, _ := fetchAndLogDIAOracleConfig(ctx, diaV2Client)
		cfg.Attestor.FetchedPriceMethodology = pm.Hex()
		cfg.Attestor.FetchedWindowSize = ws

	default:
		return nil, fmt.Errorf("unsupported oracle client type: %s", cfg.Oracle.ClientType)
	}

	// Create registry client. Uses txSigner (which falls back to keySigner
	// when tx_signer is unconfigured) to sign/send the publish transaction;
	// the on-chain registry authorizes by the EIP-712 intent signer address,
	// not by msg.sender, so this account needs no on-chain authorization.
	registryClient, err := registry.NewClient(
		txSigner,
		cfg.Registry.Address,
		cfg.RPC.RegistryURLs,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create registry client: %w", err)
	}

	// Create signer
	eip712Signer, err := signer.NewEIP712Signer(keySigner, cfg.RPC.URLs)
	if err != nil {
		return nil, fmt.Errorf("failed to create signer: %w", err)
	}

	// Create metrics collector
	metricsCollector := metrics.NewPrometheusCollector()

	return &dependencies{
		oracle:       oracleClient,
		registry:     registryClient,
		signer:       eip712Signer,
		intentSigner: keySigner,
		txSigner:     txSigner,
		metrics:      metricsCollector,
	}, nil
}
