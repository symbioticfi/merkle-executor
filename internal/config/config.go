// Package config decodes strict file-driven runtime configuration.
package config

import (
	"bytes"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-errors/errors"
	"go.yaml.in/yaml/v4"

	"github.com/symbioticfi/merkle-executor/sdk/parse"
	"github.com/symbioticfi/merkle-executor/sdk/permissions"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/providers/claims"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

type Config struct {
	Curator           Curator                  `yaml:"curator"`
	Mode              string                   `yaml:"mode"`
	Chain             Chain                    `yaml:"chain"`
	Signer            Signer                   `yaml:"signer"`
	TxManager         TxManager                `yaml:"txManager"`
	Observability     Observability            `yaml:"observability"`
	Strategies        []string                 `yaml:"strategies"`
	Discovery         Discovery                `yaml:"discovery"`
	StrategyIntervals map[string]time.Duration `yaml:"strategyIntervals,omitempty"`
	StrategyMinimums  map[string]uint64        `yaml:"strategyMinimums,omitempty"`
}

// Curator contains the operator-supplied permission service settings.
type Curator struct {
	URL string `yaml:"url"`
}

type Chain struct {
	RPCURL              string   `yaml:"rpcUrl"`
	BaseRPCURL          string   `yaml:"baseRpcUrl"`
	InfiniFiSubgraphURL string   `yaml:"infinifiSubgraphUrl"`
	WriteRPCURL         string   `yaml:"writeRpcUrl"` // Accepted for existing configuration files.
	ChainID             uint64   `yaml:"chainId"`
	BundleRelayURLs     []string `yaml:"bundleRelayUrls"`
	BundleAuthKeyEnv    string   `yaml:"bundleAuthKeyEnv"`
}

// Discovery finds automations on the chain, beside those in Strategies. It is off
// without a Factory.
type Discovery struct {
	Factory  string `yaml:"factory"`  // of the automations
	Adapters string `yaml:"adapters"` // factory of the strategies
	Registry string `yaml:"registry"` // of the strategies that the protocol approved
	// Interval also applies to who starts the listed ones.
	Interval time.Duration `yaml:"interval"`
}
type Signer struct {
	Address string `yaml:"address"`
	KeyEnv  string `yaml:"keyEnv"`
}
type Observability struct {
	Addr  string `yaml:"addr"`
	Debug bool   `yaml:"debug"`
}

const (
	DefaultKeyEnv                         = "MERKLE_EXECUTOR_PRIVATE_KEY"
	DefaultRecipeCacheEntries             = 1024
	DefaultRecipeCacheBytes        int64  = 16 << 20
	DefaultPollInterval                   = 15 * time.Second
	DefaultOperationTimeout               = 30 * time.Second
	DefaultStrategyInterval               = time.Minute
	DefaultDiscoveryInterval              = time.Minute
	DefaultConfirmations           uint64 = 2
	DefaultTransactionPollInterval        = 2 * time.Second
	StandardMulticall3                    = protocolio.StandardMulticall3
)

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Errorf("read configuration: %w", err)
	}
	var cfg Config
	d := yaml.NewDecoder(bytes.NewReader(raw))
	d.KnownFields(true)
	if err := d.Decode(&cfg); err != nil {
		return nil, errors.Errorf("decode configuration: %w", err)
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected one YAML document")
	}
	// Only operational endpoints are expanded. Secret-bearing provider configuration
	// keeps environment variable names, never interpolated values.
	cfg.Chain.RPCURL, err = expandEndpoint(cfg.Chain.RPCURL, "chain.rpcUrl")
	if err != nil {
		return nil, err
	}
	cfg.Chain.BaseRPCURL, err = expandEndpoint(cfg.Chain.BaseRPCURL, "chain.baseRpcUrl")
	if err != nil {
		return nil, err
	}
	cfg.Chain.InfiniFiSubgraphURL, err = expandEndpoint(cfg.Chain.InfiniFiSubgraphURL, "chain.infinifiSubgraphUrl")
	if err != nil {
		return nil, err
	}
	for i, endpoint := range cfg.Chain.BundleRelayURLs {
		cfg.Chain.BundleRelayURLs[i], err = expandEndpoint(endpoint, "chain.bundleRelayUrls")
		if err != nil {
			return nil, err
		}
	}
	if cfg.Mode == "" {
		cfg.Mode = "simulate"
	}
	if cfg.Signer.KeyEnv == "" {
		cfg.Signer.KeyEnv = DefaultKeyEnv
	}
	if cfg.TxManager.MaxGas == 0 {
		cfg.TxManager.MaxGas = transaction.DefaultMaxGas
	}
	if cfg.Discovery.Interval == 0 {
		cfg.Discovery.Interval = DefaultDiscoveryInterval
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func expandEndpoint(raw, field string) (string, error) {
	missing := false
	expanded := os.Expand(raw, func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			missing = true
		}
		return value
	})
	if missing || raw != "" && expanded == "" {
		return "", errors.Errorf("%s requires a nonempty value for each environment reference", field)
	}
	return expanded, nil
}

func (c *Config) Validate() error {
	if err := permissions.ValidateURL(c.Curator.URL); err != nil {
		return err
	}
	if c.Mode != "simulate" && c.Mode != "send" {
		return errors.New("mode must be simulate or send")
	}
	if c.Chain.ChainID == 0 {
		return errors.New("positive chainId required")
	}
	if c.Chain.RPCURL == "" {
		return errors.New("rpcUrl required")
	}
	rpcURL, err := url.Parse(c.Chain.RPCURL)
	if err != nil || rpcURL.Host == "" || (rpcURL.Scheme != "http" && rpcURL.Scheme != "https") {
		return errors.New("RPC endpoint must be HTTP(S)")
	}
	if c.Chain.BaseRPCURL != "" {
		baseURL, err := url.Parse(c.Chain.BaseRPCURL)
		if c.Chain.ChainID != 1 || err != nil || baseURL.Host == "" || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
			return errors.New("chain.baseRpcUrl requires an HTTP(S) Base endpoint and Ethereum chainId 1")
		}
	}
	if c.Chain.InfiniFiSubgraphURL != "" {
		if _, err := claims.NewInfiniFiIndex(c.Chain.InfiniFiSubgraphURL, nil); err != nil || c.Chain.ChainID != 1 {
			return errors.New("chain.infinifiSubgraphUrl requires a deployment URL ending in its CID and Ethereum chainId 1")
		}
	}
	if c.Signer.Address != "" {
		if _, err := parse.Address(c.Signer.Address); err != nil {
			return errors.New("signer.address must be a nonzero address when used as an assertion")
		}
	}
	if err := c.Discovery.validate(c.Signer.Address != ""); err != nil {
		return err
	}
	if len(c.Strategies) == 0 && c.Discovery.Factory == "" || len(c.Strategies) > 256 {
		return errors.New("configure 1..256 strategies, or discovery")
	}
	if c.Mode == "send" {
		if c.Signer.KeyEnv == "" {
			return errors.New("send mode requires signer.keyEnv")
		}
	}
	if err := c.TxManager.validate(c.Mode == "send"); err != nil {
		return err
	}
	seen := make(map[string]bool, len(c.Strategies))
	for i, value := range c.Strategies {
		executor, err := parse.Address(value)
		if err != nil {
			return errors.Errorf("strategy %d: invalid executor address", i+1)
		}
		canonical := strings.ToLower(executor.Hex())
		if seen[canonical] {
			return errors.Errorf("duplicate executor address %s", canonical)
		}
		seen[canonical] = true
		c.Strategies[i] = canonical
	}
	if c.StrategyIntervals, err = strategyOverrides("strategyIntervals", c.StrategyIntervals, seen); err != nil {
		return err
	}
	c.StrategyMinimums, err = strategyOverrides("strategyMinimums", c.StrategyMinimums, seen)
	return err
}

func (d Discovery) validate(sender bool) error {
	if d == (Discovery{Interval: DefaultDiscoveryInterval}) || d == (Discovery{}) {
		return nil
	}
	for _, field := range []struct{ name, value string }{{"factory", d.Factory}, {"adapters", d.Adapters}, {"registry", d.Registry}} {
		if _, err := parse.Address(field.value); err != nil {
			return errors.Errorf("discovery.%s must be a nonzero address", field.name)
		}
	}
	if d.Interval < DefaultPollInterval {
		return errors.Errorf("discovery.interval must be at least %s", DefaultPollInterval)
	}
	if !sender {
		return errors.New("discovery requires signer.address")
	}
	return nil
}

func strategyOverrides[V time.Duration | uint64](field string, values map[string]V, strategies map[string]bool) (map[string]V, error) {
	overrides := make(map[string]V, len(values))
	for address, value := range values {
		executor, err := parse.Address(address)
		canonical := strings.ToLower(executor.Hex())
		if err != nil || !strategies[canonical] {
			return nil, errors.Errorf("%s must reference configured executor addresses", field)
		}
		if _, duplicate := overrides[canonical]; duplicate {
			return nil, errors.Errorf("duplicate %s entry for %s", field, canonical)
		}
		if value <= 0 {
			return nil, errors.Errorf("%s entry for %s must be positive", field, canonical)
		}
		overrides[canonical] = value
	}
	return overrides, nil
}
