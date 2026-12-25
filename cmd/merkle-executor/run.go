package main

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/symbioticfi/merkle-executor/internal/config"
	"github.com/symbioticfi/merkle-executor/internal/observability"
	"github.com/symbioticfi/merkle-executor/sdk/chain"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/permissions"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/providers/aave"
	"github.com/symbioticfi/merkle-executor/sdk/providers/claims"
	"github.com/symbioticfi/merkle-executor/sdk/providers/cowswap"
	"github.com/symbioticfi/merkle-executor/sdk/providers/liquidlanerfq"
	"github.com/symbioticfi/merkle-executor/sdk/providers/merkl"
	"github.com/symbioticfi/merkle-executor/sdk/providers/threef"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

type environment struct {
	cfg        *config.Config
	client     *chain.Client
	planner    *keeper.Planner
	strategies []keeper.Strategy
	found      *automations
	log        logr.Logger
	close      func()
}

func planBot(ctx context.Context, path string, out io.Writer) error {
	return planBotWithHTTP(ctx, path, out, nil)
}

func planBotWithHTTP(ctx context.Context, path string, out io.Writer, httpClient *http.Client) error {
	env, err := openEnvironment(ctx, path, httpClient)
	if err != nil {
		return err
	}
	defer env.close()
	operation, cancel := context.WithTimeout(ctx, config.DefaultOperationTimeout)
	defer cancel()
	plan, err := env.planner.PrepareExecution(operation, env.strategies)
	if err != nil {
		return err
	}
	return env.writePlan(out, plan)
}

func (env *environment) writePlan(out io.Writer, plan keeper.ExecutionPlan) error {
	for _, strategy := range env.strategies {
		if failure := plan.Failures[strategy.Config.Name]; failure != nil {
			env.log.Error(failure, "strategy planning failed", "strategy", strategy.Config.Name)
		}
	}
	to, data, err := plan.Transaction()
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(struct {
		To   common.Address       `json:"to"`
		Data hexutil.Bytes        `json:"data"`
		Plan keeper.ExecutionPlan `json:"plan"`
	}{to, data, plan})
}

// openEnvironment discovers execution configuration without keys or signing state.
func openEnvironment(ctx context.Context, path string, httpClient *http.Client) (_ *environment, err error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	log, flush, err := observability.NewLogger(cfg.Observability.Debug)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			flush()
		}
	}()
	chainID := new(big.Int).SetUint64(cfg.Chain.ChainID)
	startup, cancel := context.WithTimeout(ctx, config.DefaultOperationTimeout)
	client, err := chain.Dial(startup, cfg.Chain.RPCURL, "", chainID, common.HexToAddress(config.StandardMulticall3))
	cancel()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			client.Close()
		}
	}()
	var base threef.BaseReader
	if cfg.Chain.BaseRPCURL != "" {
		baseContext, cancel := context.WithTimeout(ctx, config.DefaultOperationTimeout)
		baseClient, dialErr := chain.Dial(baseContext, cfg.Chain.BaseRPCURL, "", big.NewInt(threef.BaseChainID), common.HexToAddress(config.StandardMulticall3))
		cancel()
		if dialErr != nil {
			return nil, errors.New("connect to Base RPC for 3F claims")
		}
		base = baseClient
		close := flush
		flush = func() { baseClient.Close(); close() }
	}
	source, err := permissions.New(cfg.Curator.URL, httpClient, client)
	if err != nil {
		return nil, err
	}
	targets := make([]common.Address, len(cfg.Strategies))
	for i, sc := range cfg.Strategies {
		targets[i] = common.HexToAddress(sc)
	}
	sender := common.HexToAddress(cfg.Signer.Address)
	if cfg.Signer.Address == "" {
		discovery, cancel := context.WithTimeout(ctx, config.DefaultOperationTimeout)
		sender, err = discoverSender(discovery, client, targets)
		cancel()
		if err != nil {
			return nil, err
		}
	}
	var infiniFi *claims.InfiniFiIndex
	if cfg.Chain.InfiniFiSubgraphURL != "" {
		infiniFi, err = claims.NewInfiniFiIndex(cfg.Chain.InfiniFiSubgraphURL, httpClient)
		if err != nil {
			return nil, err
		}
	}
	directory := recipes.NewDirectory(recipes.DirectoryConfig{
		Executors: common.HexToAddress(cfg.Discovery.Factory), Adapters: common.HexToAddress(cfg.Discovery.Adapters), Registry: common.HexToAddress(cfg.Discovery.Registry),
		Listed: targets, Sender: sender, Confirmations: config.DefaultConfirmations,
		Trees: func(ctx context.Context, snapshot recipes.Snapshot) (*recipes.Tree, error) {
			raw, err := source.PermissionTree(ctx, chainID, snapshot)
			if err != nil {
				return nil, err
			}
			return recipes.DecodeTree(raw)
		},
	})
	found := &automations{
		discover: func(ctx context.Context) ([]recipes.Found, error) { return directory.Discover(ctx, client) },
		strategy: func(one recipes.Found) (s keeper.Strategy, err error) {
			name := nameOf(one.Target)
			interval := cmp.Or(cfg.StrategyIntervals[name], config.DefaultStrategyInterval)
			s.Config = keeper.Config{Name: name, Executor: name, Account: one.Account.Hex(), Interval: interval, MinimumMove: cfg.StrategyMinimums[name]}
			s.Providers, err = strategyProviders(provider.Deps{Chain: client, HTTP: httpClient}, base, infiniFi)
			return s, err
		},
		listed: map[common.Address]bool{}, interval: cfg.Discovery.Interval, log: log,
	}
	for _, target := range targets {
		found.listed[target] = true
	}
	strategies, err := found.read(ctx)
	if err != nil {
		return nil, err
	}
	planner := &keeper.Planner{PermissionSource: source, Chain: client, ChainID: chainID, Caller: sender, Sender: sender, MaxGas: cfg.TxManager.MaxGas, Confirmations: config.DefaultConfirmations, RecipeCache: recipes.NewRecipeCache(config.DefaultRecipeCacheEntries, config.DefaultRecipeCacheBytes)}
	return &environment{cfg: cfg, client: client, planner: planner, strategies: strategies, found: found, log: log,
		close: func() { client.Close(); flush() }}, nil
}

func strategyProviders(deps provider.Deps, base threef.BaseReader, infiniFi *claims.InfiniFiIndex) ([]keeper.Provider, error) {
	var providers []keeper.Provider
	for _, registration := range []struct {
		name string
		new  func(provider.Deps) (keeper.Provider, error)
	}{
		{"cowswap", cowswap.NewAutomatic}, {"merkl", merkl.NewAutomatic},
		{"liquidlane-rfq", liquidlanerfq.NewAutomatic},
		{"claims", func(d provider.Deps) (keeper.Provider, error) { return claims.NewAutomaticWithInfiniFi(d, infiniFi) }},
		{"Aave capacity", func(d provider.Deps) (keeper.Provider, error) { return aave.New(d.Chain) }},
		{"3F claims", func(d provider.Deps) (keeper.Provider, error) { return threef.NewAutomaticWithBase(d, base) }},
	} {
		p, err := registration.new(deps)
		if err != nil {
			return nil, errors.Errorf("configure provider %s: %w", registration.name, err)
		}
		providers = append(providers, p)
	}
	return providers, nil
}

func runBot(ctx context.Context, path string) error {
	return runBotWithHTTP(ctx, path, nil)
}

// runBotWithHTTP permits bounded official API fixture transports.
func runBotWithHTTP(ctx context.Context, path string, httpClient *http.Client) error {
	env, err := openEnvironment(ctx, path, httpClient)
	if err != nil {
		return err
	}
	defer env.close()
	cfg, strategies, log := env.cfg, env.strategies, env.log
	metrics := observability.NewMetrics()
	k, manager, err := newKeeper(env, metrics.Registerer())
	if err != nil {
		return err
	}
	stopSender, err := startTransactionManager(ctx, manager)
	if err != nil {
		return err
	}
	defer stopSender()
	k.Observe = metrics.Observe
	// Without sending, nothing may say that it runs.
	var statusHandler http.Handler
	if cfg.Mode == "send" {
		s := newStatus(cfg.Chain.ChainID, env.planner.Sender, env.found.listed)
		s.found(env.found.last, env.found.readAt)
		env.found.told = s.found
		k.Observe = func(strategy, outcome string) { metrics.Observe(strategy, outcome); s.observe(strategy, outcome) }
		k.Confirmed = s.confirmed
		statusHandler = s
	}
	metrics.Ready(true)
	defer metrics.Ready(false)
	serverErrors := make(chan error, 1)
	if cfg.Observability.Addr != "" {
		server := metrics.Server(cfg.Observability.Addr, statusHandler)
		listener, err := net.Listen("tcp", cfg.Observability.Addr)
		if err != nil {
			return errors.New("observability listener failed")
		}
		go serveMetrics(server, listener, serverErrors)
		defer func() {
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
		}()
	}
	log.Info("merkle executor started", "mode", cfg.Mode, "strategies", len(strategies), "chainId", cfg.Chain.ChainID)
	return pollKeeper(ctx, k, env.found, metrics, serverErrors)
}

func serveMetrics(server *http.Server, listener net.Listener, stopped chan<- error) {
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		stopped <- errors.New("observability server failed")
	}
}

func pollKeeper(ctx context.Context, k *keeper.Keeper, found *automations, metrics *observability.Metrics, serverErrors <-chan error) (err error) {
	defer func() {
		if err != nil && k.Pending() {
			err = errors.Errorf("runtime stopped with pending work; process-local tracking is lost: %w", err)
		}
	}()
	for {
		if found != nil {
			found.refresh(ctx, k)
		}
		err := k.Tick(ctx)
		// One that can't run is its own business: the service still works.
		metrics.Ready(keeper.OnlyStrategyFailures(err))
		if err != nil && ctx.Err() == nil {
			k.Log.Error(err, "runtime iteration failed", "pending", k.Pending())
		}
		if ctx.Err() != nil {
			return stopped(ctx, k)
		}
		interval := config.DefaultPollInterval
		if k.Pending() {
			interval = config.DefaultTransactionPollInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return stopped(ctx, k)
		case err := <-serverErrors:
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// Recipe work is not urgent: bid a low recent tip and let replacements raise it.
var recipeFees = transaction.FeeHistoryPolicy{BlockCount: 20, RewardPercentile: 25, MinPriorityFeeWei: 1_000_000, MaxPriorityFeeWei: 100_000_000}

func newKeeper(env *environment, reg prometheus.Registerer) (*keeper.Keeper, *transaction.Manager, error) {
	k := &keeper.Keeper{Planner: env.planner, Strategies: env.strategies, Mode: env.cfg.Mode, OperationTimeout: config.DefaultOperationTimeout, Log: env.log}
	var manager *transaction.Manager
	if env.cfg.Mode == "send" {
		txSigner, err := signerFromEnv(env.cfg.Signer.KeyEnv)
		if err != nil {
			return nil, nil, err
		}
		sender := env.planner.Sender
		if sender == (common.Address{}) {
			sender = env.planner.Caller
		}
		if txSigner.Address() != sender {
			return nil, nil, errors.New("signer key does not match configured sender")
		}
		txConfig := env.cfg.TxManager.SenderConfig()
		relays := env.cfg.Chain.BundleRelayURLs
		authEnv := env.cfg.Chain.BundleAuthKeyEnv
		authKey := os.Getenv(authEnv)
		if (len(relays) != 0 || relays == nil && env.cfg.Chain.ChainID == 1) && authEnv != "" && authKey == "" {
			return nil, nil, errors.Errorf("bundle authentication key %s is empty", authEnv)
		}
		txConfig.BundleRouter, err = transaction.NewBundleRouter(env.cfg.Chain.ChainID, relays, authKey)
		if err != nil {
			return nil, nil, err
		}
		if env.cfg.Chain.ChainID == 1 && txConfig.BundleRouter == nil {
			return nil, nil, errors.New("Ethereum mainnet sending requires a bundle route")
		}
		manager, err = transaction.New(env.client, txSigner, env.planner.ChainID, txConfig, env.log)
		if err != nil {
			return nil, nil, errors.Errorf("configure transaction manager: %w", err)
		}
		manager.Metrics, err = transaction.NewMetrics(prometheus.WrapRegistererWithPrefix("merkle_executor_", reg))
		if err != nil {
			return nil, nil, errors.Errorf("register transaction metrics: %w", err)
		}
		sending := manager.Sender("merkle-executor")
		sending.FeeHistoryPolicy = recipeFees
		k.Sender = sending
		target, err := env.cfg.TxManager.TargetBaseFeeWei()
		if err != nil {
			return nil, nil, err
		}
		if target.Sign() != 0 {
			k.MaxFeeWait = env.cfg.TxManager.MaxFeeWait
			k.FeeReady = func(ctx context.Context) (bool, error) {
				header, err := env.client.HeaderByNumber(ctx, nil)
				if err != nil {
					return false, protocolio.Failure("read base fee", err)
				}
				if header == nil || header.BaseFee == nil {
					return false, errors.New("latest header has no base fee")
				}
				return header.BaseFee.Cmp(target) <= 0, nil
			}
		}
	}
	return k, manager, nil
}

// The host starts and drains accepted work explicitly, before closing the RPC client.
func startTransactionManager(ctx context.Context, manager *transaction.Manager) (func(), error) {
	if manager == nil {
		return func() {}, nil
	}
	startup, cancel := context.WithTimeout(ctx, config.DefaultOperationTimeout)
	err := manager.Initialize(startup)
	cancel()
	if err != nil {
		return nil, errors.Errorf("initialize transaction manager: %w", err)
	}
	run, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Start(run)
	}()
	return func() {
		stop()
		<-done
	}, nil
}

func stopped(ctx context.Context, k *keeper.Keeper) error {
	if k.Pending() {
		return ctx.Err()
	}
	return nil
}
