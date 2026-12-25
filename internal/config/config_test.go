package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const validConfig = `curator:
  url: http://127.0.0.1:1/api/v1
chain:
  chainId: 1
  rpcUrl: http://127.0.0.1:8545
signer:
  address: '0x0000000000000000000000000000000000000001'
strategies:
  - '0x0000000000000000000000000000000000000002'
`

func writeConfig(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestConfigurationDefaultsAndPaths(t *testing.T) {
	t.Parallel()
	p := writeConfig(t, validConfig)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != "simulate" || c.Signer.KeyEnv != DefaultKeyEnv {
		t.Fatal(c)
	}
}
func TestRPCEnvironmentReferences(t *testing.T) {
	const read = "http://127.0.0.1:8545"
	t.Setenv("MERKLE_TEST_READ_RPC", read)
	t.Setenv("MERKLE_TEST_EMPTY_RPC", "")
	t.Setenv("MERKLE_TEST_UNSET_RPC", "")
	if err := os.Unsetenv("MERKLE_TEST_UNSET_RPC"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, readURL, writeURL, errField string
	}{
		{name: "omit write", readURL: "$MERKLE_TEST_READ_RPC"},
		{name: "ignore write environment", readURL: read, writeURL: "${MERKLE_TEST_UNSET_RPC}"},
		{name: "ignore old write endpoint", readURL: read, writeURL: "disabled"},
		{name: "missing read", readURL: "$MERKLE_TEST_UNSET_RPC", errField: "chain.rpcUrl"},
		{name: "empty read path variable", readURL: read + "/${MERKLE_TEST_EMPTY_RPC}", errField: "chain.rpcUrl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(validConfig, read, tc.readURL, 1)
			if tc.writeURL != "" {
				raw = strings.Replace(raw, "signer:", "  writeRpcUrl: "+tc.writeURL+"\nsigner:", 1)
			}
			c, err := Load(writeConfig(t, raw))
			if tc.errField != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errField) || strings.Contains(err.Error(), "http") {
					t.Fatal("expected a configuration error identifying only the RPC field")
				}
				return
			}
			if err != nil || c.Chain.RPCURL != read || c.Chain.WriteRPCURL != tc.writeURL {
				t.Fatal("unexpected endpoint resolution")
			}
		})
	}
}

func TestRejectMalformedConfiguration(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"unknown":           validConfig + "typo: true\n",
		"multiple":          validConfig + "---\nmode: send\n",
		"zero caller":       strings.Replace(validConfig, "0000000000000000000000000000000000000001", "0000000000000000000000000000000000000000", 1),
		"send without fee":  validConfig + "mode: send\n",
		"negative interval": validConfig + "pollInterval: -1s\n",
		"missing rpc":       strings.Replace(validConfig, "http://127.0.0.1:8545", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, text)); err == nil {
				t.Fatal("accepted invalid config")
			}
		})
	}
}
func TestTransactionLimitsAndObsoleteSettings(t *testing.T) {
	t.Parallel()
	for name, block := range map[string]string{
		"fixed confirmations":          "confirmations: 2",
		"fixed polling":                "pollIntervalMs: 2000",
		"fixed broadcast":              "broadcastTimeoutMs: 5000",
		"fixed horizon":                "horizon: {maxBlocks: 6}",
		"unsupported static fee":       "maxFeePerGas: '30000000000'",
		"unsupported passive timeout":  "lateReceiptTimeoutMs: 600000",
		"unsupported passive hash cap": "lateReceiptMaxHashes: 1024",
		"negative fee":                 "maxFeeGwei: -1",
		"nan fee":                      "maxFeeGwei: .nan",
		"infinite fee":                 "maxFeeGwei: .inf",
		"negative broadcast":           "broadcastTimeoutMs: -1",
		"overflow broadcast":           "broadcastTimeoutMs: 9223372036854775807",
		"pending shorter than bump":    "pendingTimeoutMs: 1000",
		"horizon too long":             "horizon: {maxBlocks: 13}",
		"nan percentile":               "horizon: {congestedRewardPercentile: .nan}",
		"tip ordering":                 "horizon: {tipFloorGwei: 16}",
		"gas headroom":                 "horizon: {gasHeadroomBps: 2000, fallbackGasHeadroomBps: 1000}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, validConfig+"txManager:\n  "+block+"\n")); err == nil {
				t.Fatal("accepted invalid transaction policy")
			}
		})
	}
}

func TestGlobalMulticallAddressIsFixed(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{{"", true}, {StandardMulticall3, false}, {"0x0000000000000000000000000000000000000005", false}, {"0x0000000000000000000000000000000000000000", false}, {"not-address", false}} {
		t.Run(tc.value, func(t *testing.T) {
			text := validConfig
			if tc.value != "" {
				text = strings.Replace(text, "  chainId: 1", "  chainId: 1\n  multicall3: '"+tc.value+"'", 1)
			}
			_, err := Load(writeConfig(t, text))
			if (err == nil) != tc.valid {
				t.Fatalf("multicall address validation: %v", err)
			}
		})
	}
}

func TestRuntimePolicyFieldsAreNotConfiguration(t *testing.T) {
	for _, field := range []string{
		"recipeCacheBytes: 0", "recipeCacheBytes: 16777216",
		"pollInterval: 15s", "operationTimeout: 30s", "httpTimeout: 15s",
	} {
		t.Run(field, func(t *testing.T) {
			if _, err := Load(writeConfig(t, validConfig+field+"\n")); err == nil {
				t.Fatal("fixed runtime field accepted")
			}
		})
	}
}

func TestExecutorOnlyStrategyUsesRequiredCurator(t *testing.T) {
	text := strings.ReplaceAll(validConfig, "    account: '0x0000000000000000000000000000000000000003'\n", "")
	text = strings.ReplaceAll(text, "    tree: permissions.json\n", "")
	if _, err := Load(writeConfig(t, text)); err != nil {
		t.Fatalf("executor-only curator configuration rejected: %v", err)
	}
}

func TestCuratorValidationRejectsObsoleteAndUnsafeConfiguration(t *testing.T) {
	for name, raw := range map[string]string{
		"account mapping":  strategyConfig("  - executor: '0x0000000000000000000000000000000000000002'\n    account: '0x0000000000000000000000000000000000000003'\n"),
		"file mapping":     strategyConfig("  - executor: '0x0000000000000000000000000000000000000002'\n    tree: permissions.json\n"),
		"missing curator":  strings.Replace(validConfig, "curator:\n  url: http://127.0.0.1:1/api/v1\n", "", 1),
		"credential URL":   strings.Replace(validConfig, "http://127.0.0.1:1/api/v1", "https://user:secret@example.invalid/api/v1", 1),
		"query URL":        strings.Replace(validConfig, "http://127.0.0.1:1/api/v1", "http://example.invalid/api/v1?token=private", 1),
		"API key":          strings.Replace(validConfig, "curator:", "curator:\n  apiKeyEnv: CURATOR_TEST_TOKEN", 1),
		"negative timeout": strings.Replace(validConfig, "curator:", "curator:\n  timeoutSeconds: -1", 1),
		"large timeout":    strings.Replace(validConfig, "curator:", "curator:\n  timeoutSeconds: 121", 1),
		"negative bound":   strings.Replace(validConfig, "curator:", "curator:\n  maxResponseBytes: -1", 1),
		"large bound":      strings.Replace(validConfig, "curator:", "curator:\n  maxResponseBytes: 16777217", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, raw)); err == nil {
				t.Fatal("invalid curator configuration accepted")
			}
		})
	}
}

func TestMinimalConfigurationDerivesSignerAndUsesStandardConstants(t *testing.T) {
	for _, mode := range []string{"simulate", "send"} {
		t.Run(mode, func(t *testing.T) {
			raw := strings.Replace(validConfig, "signer:\n  address: '0x0000000000000000000000000000000000000001'\n", "", 1)
			raw += "mode: " + mode + "\ntxManager:\n  maxFeeGwei: 30\n"
			cfg, err := Load(writeConfig(t, raw))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Signer.Address != "" || cfg.Signer.KeyEnv != DefaultKeyEnv {
				t.Fatalf("unexpected defaults: %+v", cfg)
			}
		})
	}
}

func TestRuntimePolicyRejectsFixedFields(t *testing.T) {
	for name, override := range map[string]string{
		"poll": "pollInterval: 1s\n", "operation": "operationTimeout: 1s\n", "http": "httpTimeout: 1s\n",
		"confirmations": "txManager: {confirmations: 1}\n", "transaction poll": "txManager: {pollInterval: 1s}\n",
		"horizon": "txManager: {horizon: {maxBlocks: 8}}\n", "broadcast": "txManager: {broadcastTimeoutMs: 1000}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, validConfig+override)); err == nil {
				t.Fatal("non-configurable runtime setting accepted")
			}
		})
	}
}

func TestRuntimeRejectsManualProviders(t *testing.T) {
	for _, name := range []string{"static", "rpc", "http", "cowswap", "merkl", "liquidlane-rfq"} {
		t.Run(name, func(t *testing.T) {
			raw := strategyConfig("  - executor: '0x0000000000000000000000000000000000000002'\n    providers:\n      - name: " + name + "\n        config: {}\n")
			if _, err := Load(writeConfig(t, raw)); err == nil {
				t.Fatalf("manual provider accepted: %v", err)
			}
		})
	}
}

func TestCuratorTransportUsesFixedEffectivePolicy(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		invalid      bool
	}{
		{"omitted", "", false}, {"zero", "  timeoutSeconds: 0\n  maxResponseBytes: 0\n", true}, {"fixed", "  timeoutSeconds: 10\n  maxResponseBytes: 2097152\n", true}, {"different timeout", "  timeoutSeconds: 11\n", true}, {"different bound", "  maxResponseBytes: 1048576\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(validConfig, "curator:\n", "curator:\n"+tc.fields, 1)
			_, err := Load(writeConfig(t, raw))
			if tc.invalid {
				if err == nil {
					t.Fatal("non-configurable curator transport setting accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

		})
	}
}

func strategyConfig(body string) string {
	prefix, _, _ := strings.Cut(validConfig, "strategies:\n")
	return prefix + "strategies:\n" + body
}

func TestScalarStrategyAddressSchema(t *testing.T) {
	const mixed = "0xaBcDeF0000000000000000000000000000000001"
	const canonical = "0xabcdef0000000000000000000000000000000001"
	const other = "0x0000000000000000000000000000000000000002"
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"one", "  - '" + mixed + "'\n", []string{canonical}},
		{"lowercase", "  - '" + canonical + "'\n", []string{canonical}},
		{"uppercase", "  - '0x" + strings.ToUpper(mixed[2:]) + "'\n", []string{canonical}},
		{"ordered", "  - '" + mixed + "'\n  - '" + other + "'\n", []string{canonical, other}},
		{"reordered", "  - '" + other + "'\n  - '" + mixed + "'\n", []string{other, canonical}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, strategyConfig(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Strategies, tc.want) {
				t.Fatalf("strategies=%v want%v", cfg.Strategies, tc.want)
			}
		})
	}
	many := strings.Builder{}
	for i := 1; i <= 257; i++ {
		fmt.Fprintf(&many, "  - '0x%040x'\n", i)
	}
	for name, body := range map[string]string{
		"empty list": "  []\n", "too many": many.String(), "empty": "  - ''\n", "zero": "  - '0x0000000000000000000000000000000000000000'\n", "invalid": "  - invalid\n", "short": "  - '0x1'\n", "number": "  - 1\n", "null": "  - null\n", "duplicate": "  - '" + mixed + "'\n  - '" + canonical + "'\n",
		"named object": "  - name: custom\n    executor: '" + mixed + "'\n", "unnamed object": "  - executor: '" + mixed + "'\n", "label": "  - executor-" + canonical + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, strategyConfig(body))); err == nil {
				t.Fatal("invalid strategy accepted")
			}
		})
	}
}

func TestStrategyIntervals(t *testing.T) {
	const address = "0xabcdef0000000000000000000000000000000001"
	const mixed = "0xaBcDeF0000000000000000000000000000000001"
	const prefix = validConfig + "  - '" + address + "'\nstrategyIntervals:\n"
	const entry = "  '" + mixed + "': "
	cfg, err := Load(writeConfig(t, prefix+entry+"6h\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.StrategyIntervals) != 1 || cfg.StrategyIntervals[address] != 6*time.Hour {
		t.Fatalf("unexpected strategy intervals %v", cfg.StrategyIntervals)
	}
	for name, override := range map[string]string{
		"unknown":   "  '0x0000000000000000000000000000000000000003': 1h",
		"invalid":   "  '0x1': 1h",
		"duplicate": entry + "6h\n  '" + address + "': 1h",
		"zero":      entry + "0s",
		"negative":  entry + "-1h",
		"unitless":  entry + "60",
		"malformed": entry + "six hours",
		"null":      entry + "null",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, prefix+override+"\n")); err == nil {
				t.Fatal("invalid strategy interval accepted")
			}
		})
	}
}

func TestStrategyMinimums(t *testing.T) {
	const address = "0xabcdef0000000000000000000000000000000001"
	const prefix = validConfig + "  - '" + address + "'\nstrategyMinimums:\n"
	cfg, err := Load(writeConfig(t, prefix+"  '0xaBcDeF0000000000000000000000000000000001': 1000000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.StrategyMinimums) != 1 || cfg.StrategyMinimums[address] != 1000000 {
		t.Fatalf("unexpected strategy minimums %v", cfg.StrategyMinimums)
	}
	for name, override := range map[string]string{
		"unknown":    "  '0x0000000000000000000000000000000000000003': 1",
		"zero":       "  '" + address + "': 0",
		"negative":   "  '" + address + "': -1",
		"fractional": "  '" + address + "': 0.5",
		"overflow":   "  '" + address + "': 20000000000000000000",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, prefix+override+"\n")); err == nil {
				t.Fatal("invalid strategy minimum accepted")
			}
		})
	}
}

func TestValidateStoresCanonicalAddresses(t *testing.T) {
	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Strategies = []string{"0xaBcDeF0000000000000000000000000000000001"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Strategies[0] != "0xabcdef0000000000000000000000000000000001" {
		t.Fatal("direct validation did not canonicalize")
	}
	cfg.Strategies = append(cfg.Strategies, "0xABCDEF0000000000000000000000000000000001")
	if err := cfg.Validate(); err == nil {
		t.Fatal("direct validation accepted duplicate")
	}
	cfg.Strategies = []string{"invalid"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("invalid executor accepted")
	}
}

func TestLoadEndpointAndSenderBoundaries(t *testing.T) {
	t.Setenv("MERKLE_TEST_RELAY", "https://relay.invalid")
	const endpoint = "  bundleRelayUrls: [\"${MERKLE_TEST_RELAY}\"]\n"
	text := strings.Replace(validConfig, "signer:", endpoint+"signer:", 1)
	cfg, err := Load(writeConfig(t, text))
	if err != nil || !slices.Equal(cfg.Chain.BundleRelayURLs, []string{"https://relay.invalid"}) {
		t.Fatalf("relay expansion: %v, %v", cfg, err)
	}
	t.Setenv("MERKLE_TEST_RELAY", "")
	if _, err := Load(writeConfig(t, text)); err == nil || !strings.Contains(err.Error(), "chain.bundleRelayUrls") {
		t.Fatalf("missing relay variable: %v", err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*Config)
		field  string
	}{
		{"unknown mode", func(c *Config) { c.Mode = "commit" }, "mode"},
		{"zero chain", func(c *Config) { c.Chain.ChainID = 0 }, "chainId"},
		{"non-HTTP endpoint", func(c *Config) { c.Chain.RPCURL = "file:///tmp/rpc" }, "HTTP(S)"},
		{"send without credential name", func(c *Config) { c.Mode, c.Signer.KeyEnv = "send", "" }, "keyEnv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := *cfg
			tc.change(&input)
			if err := input.Validate(); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("validation: %v", err)
			}
		})
	}
}

func TestInfiniFiIndexEndpoint(t *testing.T) {
	endpoint := "https://graph.example/private/deployments/id/Qm" + strings.Repeat("a", 44)
	t.Setenv("INFINIFI_TEST_URL", endpoint)
	t.Setenv("INFINIFI_EMPTY_URL", "")
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"configured", "${INFINIFI_TEST_URL}", true},
		{"empty", "${INFINIFI_EMPTY_URL}", false},
		{"not a deployment", "https://graph.example/private/latest", false},
		{"other chain", endpoint, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(validConfig, "signer:", "  infinifiSubgraphUrl: '"+tc.value+"'\nsigner:", 1)
			if tc.name == "other chain" {
				raw = strings.Replace(raw, "chainId: 1", "chainId: 8453", 1)
			}
			got, err := Load(writeConfig(t, raw))
			if tc.valid {
				if err != nil || got.Chain.InfiniFiSubgraphURL != endpoint {
					t.Fatal("missing InfiniFi endpoint", err)
				}
			} else if err == nil || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), "chain.infinifiSubgraphUrl") {
				t.Fatalf("expected redacted endpoint error, got %v", err)
			}
		})
	}
}

func TestDiscovery(t *testing.T) {
	t.Parallel()
	const discovery = "discovery:\n  factory: '0x000000000000000000000000000000000000000A'\n  adapters: '0x000000000000000000000000000000000000000b'\n  registry: '0x000000000000000000000000000000000000000c'\n"
	const listed = "strategies:\n  - '0x0000000000000000000000000000000000000002'\n"
	const signer = "signer:\n  address: '0x0000000000000000000000000000000000000001'\n"
	for _, tc := range []struct {
		name, config, err string
		interval          time.Duration
	}{
		{name: "beside listed ones", config: validConfig + discovery, interval: DefaultDiscoveryInterval},
		{name: "alone", config: strings.Replace(validConfig, listed, "", 1) + discovery + "  interval: 5m\n", interval: 5 * time.Minute},
		{name: "without it", config: validConfig, interval: DefaultDiscoveryInterval},
		{name: "nothing to run", config: strings.Replace(validConfig, listed, "", 1), err: "strategies"},
		{name: "no sender", config: strings.Replace(validConfig, signer, "", 1) + discovery, err: "signer.address"},
		{name: "a missing registry", config: strings.Replace(validConfig+discovery, "  registry: '0x000000000000000000000000000000000000000c'\n", "", 1), err: "discovery.registry"},
		{name: "a zero factory", config: strings.Replace(validConfig+discovery, "00000A'", "000000'", 1), err: "discovery.factory"},
		{name: "a missing factory", config: validConfig + "discovery:\n  interval: 5m\n", err: "discovery.factory"},
		{name: "too often", config: validConfig + discovery + "  interval: 1s\n", err: "discovery.interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(writeConfig(t, tc.config))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || c.Discovery.Interval != tc.interval {
				t.Fatal(c, err)
			}
		})
	}
}
