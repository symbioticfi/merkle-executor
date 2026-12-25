package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/symbioticfi/merkle-executor/internal/config"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	distributor "github.com/symbioticfi/merkle-executor/sdk/bindings/merkldistributor"
	accountbinding "github.com/symbioticfi/merkle-executor/sdk/bindings/merkleaccount"
	multicall "github.com/symbioticfi/merkle-executor/sdk/bindings/multicall3"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/chain"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	wire "github.com/symbioticfi/merkle-executor/sdk/protocoltypes"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/providers/merkl"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func TestMerklPlannerNetworkRequestCounts(t *testing.T) {
	account, token, dist, aggregate, target, caller := common.HexToAddress("0x03"), common.HexToAddress("0x01"), common.HexToAddress("0x04"), common.HexToAddress(protocolio.StandardMulticall3), common.HexToAddress("0x06"), common.HexToAddress("0x07")
	root := crypto.Keccak256Hash(protocolio.AddressWord(account), protocolio.AddressWord(token), protocolio.Word(big.NewInt(100)))
	claim := distributor.NewMerklDistributor().PackClaim([]common.Address{account}, []common.Address{token}, []*big.Int{big.NewInt(100)}, [][][32]byte{{}})
	leaf := recipes.Leaf{Target: dist, Value: new(big.Int), Data: claim, DataMask: make([]byte, len(claim))}
	var err error
	leaf.Hash, err = recipes.HashLeaf(leaf)
	if err != nil {
		t.Fatal(err)
	}
	recipe := recipes.Recipe{Steps: [][]byte{issuerStep(t, recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, big.NewInt(1), [][32]byte{leaf.Hash}, [][]*big.Int{{}})}}
	recipeHash, err := recipes.HashRecipe(recipe)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[uint64]*types.Header{11: {Number: big.NewInt(11), Difficulty: new(big.Int), GasLimit: 30_000_000, Time: 1000}, 12: {Number: big.NewInt(12), Difficulty: new(big.Int), GasLimit: 30_000_000, Time: 1001}, 13: {Number: big.NewInt(13), Difficulty: new(big.Int), GasLimit: 30_000_000, Time: 1002}}
	eABI := executor.NewRecipeExecutor().GetABI()
	event := eABI.Events["SetRecipe"]
	eventData, err := event.Inputs.NonIndexed().Pack(recipe.Queries, recipe.Steps)
	if err != nil {
		t.Fatal(err)
	}
	log := types.Log{Address: target, Topics: []common.Hash{event.ID, recipeHash}, Data: eventData, BlockNumber: 11, BlockHash: headers[11].Hash()}
	var contract func(common.Address, []byte) []byte
	contract = func(to common.Address, data []byte) []byte {
		if to == aggregate {
			method := multicall.NewMulticall3().GetABI().Methods["aggregate3"]
			args, err := method.Inputs.Unpack(data[4:])
			if err != nil {
				t.Fatal(err)
			}
			calls := *abi.ConvertType(args[0], new([]multicall.Multicall3Call3)).(*[]multicall.Multicall3Call3)
			results := make([]multicall.Multicall3Result, len(calls))
			for i, c := range calls {
				results[i] = multicall.Multicall3Result{Success: true, ReturnData: contract(c.Target, c.CallData)}
			}
			raw, err := method.Outputs.Pack(results)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		var a abi.ABI
		switch to {
		case target:
			a = eABI
		case account:
			a = accountbinding.NewMerkleAccount().GetABI()
		case dist:
			a = distributor.NewMerklDistributor().GetABI()
		case caller:
			// With another sender, startup asks whether it is let in.
			a = accessmanager.NewAccessManager().GetABI()
		default:
			t.Fatalf("unexpected target %s", to)
		}
		method, err := a.MethodById(data[:4])
		if err != nil {
			t.Fatal(err)
		}
		var values []any
		switch method.Name {
		case "account":
			values = []any{account}
		case "caller":
			values = []any{caller}
		case "recipeHash":
			values = []any{recipeHash}
		case "recipeBlock":
			values = []any{big.NewInt(11)}
		case "adapter":
			values = []any{target}
		case "root":
			values = []any{leaf.Hash}
		case "hasRole":
			values = []any{true}
		case "getMerkleRoot":
			values = []any{root}
		case "canCall":
			values = []any{true, uint32(0)}
		case "getTargetFunctionRole":
			values = []any{uint64(1)}
		case "claimRecipient":
			values = []any{common.Address{}}
		case "claimed":
			values = []any{big.NewInt(80), big.NewInt(900), root}
		case "execute":
			values = []any{[]*big.Int{new(big.Int)}}
		default:
			t.Fatalf("unexpected getter %s", method.Name)
		}
		raw, err := method.Outputs.Pack(values...)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	requests, arrays, methods := 0, 0, 0
	currentHead := uint64(12)
	advanceOnValidation := false
	simulationBlock := `"0xc"`
	latestReads := 0
	var mu sync.Mutex
	var failNonce atomic.Bool
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		type request struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		var reqs []request
		batch := raw[0] == '['
		if batch {
			arrays++
			_ = json.Unmarshal(raw, &reqs)
		} else {
			reqs = make([]request, 1)
			_ = json.Unmarshal(raw, &reqs[0])
		}
		requests++
		methods += len(reqs)
		responses := make([]any, len(reqs))
		for i, q := range reqs {
			var value any
			switch q.Method {
			case "eth_getTransactionCount":
				if failNonce.Load() {
					responses[i] = map[string]any{"jsonrpc": "2.0", "id": q.ID, "error": map[string]any{"code": -32001, "message": "unavailable"}}
					continue
				}
				value = "0x0"
			case "eth_chainId":
				value = "0x1"
			case "eth_getBlockByNumber":
				if string(q.Params[0]) == `"latest"` {
					latestReads++
					if advanceOnValidation && latestReads == 2 {
						currentHead = 13
					}
				}
				n := currentHead
				if string(q.Params[0]) != `"latest"` {
					var encoded string
					_ = json.Unmarshal(q.Params[0], &encoded)
					parsed, err := hexutil.DecodeUint64(encoded)
					if err != nil {
						t.Error(err)
					}
					n = parsed
				}
				value = headers[n]
			case "eth_getLogs":
				value = []types.Log{log}

			case "eth_call":
				var call struct {
					To    common.Address
					From  common.Address
					Input hexutil.Bytes
					Gas   hexutil.Uint64
				}
				_ = json.Unmarshal(q.Params[0], &call)
				if call.To == target && bytes.Equal(call.Input[:4], eABI.Methods["execute"].ID) {
					if call.From != caller || string(q.Params[1]) != simulationBlock || uint64(call.Gas) != min(headers[currentHead].GasLimit, uint64(16_777_216)) {
						t.Errorf("simulation context changed caller=%s block=%s gas=%d", call.From, q.Params[1], call.Gas)
					}
				}
				value = hexutil.Bytes(contract(call.To, call.Input))
			default:
				t.Fatalf("unexpected RPC %s", q.Method)
			}
			responses[i] = map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": value}
		}
		if batch {
			_ = json.NewEncoder(w).Encode(responses)
		} else {
			_ = json.NewEncoder(w).Encode(responses[0])
		}
	}))
	defer rpc.Close()
	rewards := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]wire.MerklEntry{{Chain: wire.MerklChain{ID: 1}, Rewards: []wire.MerklReward{{Token: wire.MerklToken{Address: token.Hex()}, Amount: "100", Claimed: "80", Pending: "0", Proofs: []string{}}}}})
	}))
	defer rewards.Close()
	backend, err := chain.Dial(context.Background(), rpc.URL, "", big.NewInt(1), aggregate)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	endpoint, _ := url.Parse(rewards.URL)
	p, err := merkl.NewAutomatic(provider.Deps{Chain: backend, HTTP: &http.Client{Transport: serviceRewriteTransport{host: "api.merkl.xyz", target: endpoint}}})
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := json.Marshal(map[string]any{"chainId": 1, "root": leaf.Hash.Hex(), "leaves": []any{map[string]any{"hash": leaf.Hash.Hex(), "target": dist.Hex(), "value": "zero", "data": hexutil.Encode(claim), "dataMask": hexutil.Encode(leaf.DataMask), "proof": []string{}}}})
	path := filepath.Join(t.TempDir(), "tree.json")
	if err := os.WriteFile(path, tree, 0600); err != nil {
		t.Fatal(err)
	}
	planner := keeper.Planner{Chain: backend, ChainID: big.NewInt(1), Caller: caller}

	var previous []byte
	for _, advanced := range []bool{false, true} {
		planner.RecipeCache = recipes.NewRecipeCache(1, 1<<20)
		t.Run(map[bool]string{false: "same", true: "advanced"}[advanced], func(t *testing.T) {
			for _, warm := range []bool{false, true} {
				t.Run(map[bool]string{false: "cold", true: "warm"}[warm], func(t *testing.T) {
					mu.Lock()
					latestReads = 0
					currentHead = 12
					advanceOnValidation = advanced
					simulationBlock = `"0xc"`
					if advanced {
						simulationBlock = `"0xd"`
					}
					requests, arrays, methods = 0, 0, 0
					mu.Unlock()
					plan, err := planner.Prepare(t.Context(), keeper.Strategy{Config: keeper.Config{Account: account.Hex(), Executor: target.Hex(), Tree: path}, Providers: []keeper.Provider{p}})
					// A moved head adds no reads: block hashes are not re-proven, and a warm
					// cache hit skips the recipe event logs.
					wantMethods, wantRequests, wantArrays := 8, 8, 0
					if warm {
						wantMethods--
						wantRequests--
					}
					mu.Lock()
					gotRequests, gotArrays, gotMethods := requests, arrays, methods
					mu.Unlock()
					if err != nil || gotRequests != wantRequests || gotArrays != wantArrays || gotMethods != wantMethods || len(plan.Outputs) != 1 || !bytes.Equal(plan.Outputs[0][0].Actions["0:0"], claim) {
						t.Fatalf("Merkl Prepare requests=%d arrays=%d methods=%d error=%v", gotRequests, gotArrays, gotMethods, err)
					}
					if previous != nil && !bytes.Equal(previous, plan.Calldata) {
						t.Fatal("head advance changed approved execution")
					}
					previous = bytes.Clone(plan.Calldata)
					mu.Lock()
					requests, arrays, methods = 0, 0, 0
					mu.Unlock()
					wantMethods, wantArrays = 3, 0
					err = recipes.ValidatePreparedBatch(t.Context(), planner.Chain,
						[]recipes.PreparedRecipe{{Snapshot: plan.Recipe, Recipe: recipe}},
						[]recipes.ExecutorCall{{Executor: target, Data: plan.Calldata}},
						[][]common.Hash{plan.Leaves}, []map[uint]string{plan.Results}, planner.Caller)
					mu.Lock()
					gotRequests, gotArrays, gotMethods = requests, arrays, methods
					mu.Unlock()
					if err != nil || gotRequests != 3 || gotArrays != wantArrays || gotMethods != wantMethods {
						t.Fatalf("Validate requests=%d arrays=%d methods=%d error=%v", gotRequests, gotArrays, gotMethods, err)
					}
				})
			}
		})
	}
	t.Run("host lifecycle", func(t *testing.T) {
		mu.Lock()
		advanceOnValidation = false
		currentHead = 12
		simulationBlock = `"0xc"`
		mu.Unlock()
		certificate := servicePermissionCertificate(t, tree, target, account)
		hostMerklLifecycle(t, rpc.URL, endpoint, certificate, target, claim, &failNonce)
	})
}

// Exercise host startup, the authenticated plan and shutdown against the same RPC fixture.
func hostMerklLifecycle(t *testing.T, rpcURL string, rewards *url.URL, certificate []byte, target common.Address, claim []byte, failNonce *atomic.Bool) {
	t.Helper()
	curator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(certificate)
	}))
	defer curator.Close()
	client := &http.Client{Transport: serviceRewriteTransport{host: "api.merkl.xyz", target: rewards}}
	cfg := testCLIConfig("")
	cfg.Chain.ChainID, cfg.Chain.RPCURL = 1, rpcURL
	cfg.Curator.URL, cfg.Signer.Address = curator.URL, ""
	cfg.Strategies = []string{target.Hex()}
	path := writeCLIConfig(t, t.TempDir(), cfg)
	var output bytes.Buffer
	if err := planBotWithHTTP(t.Context(), path, &output, client); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		To   common.Address
		Plan keeper.ExecutionPlan
	}
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil || decoded.To != target || len(decoded.Plan.Members) != 1 {
		t.Fatalf("host plan target or membership: %s (%v)", output.String(), err)
	}
	actions := decoded.Plan.Members[0].Plan.Outputs
	found := false
	for _, outputs := range actions {
		for _, out := range outputs {
			found = found || bytes.Equal(out.Actions["0:0"], claim)
		}
	}
	if !found {
		t.Fatal("host plan lost the authenticated Merkl claim")
	}

	t.Run("redirected permissions", func(t *testing.T) {
		var followed atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			followed.Add(1)
			_, _ = w.Write(certificate)
		}))
		defer other.Close()
		redirect := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
		defer redirect.Close()
		input := cfg
		input.Curator.URL = redirect.URL
		path := writeCLIConfig(t, t.TempDir(), input)
		if out, err := executeCLI(t, "plan", "--config", path); err == nil || !strings.Contains(err.Error(), "307") || out != "" {
			t.Fatalf("redirected certificate produced plan %q, error %v", out, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		runService(t, ctx, path, "error", 1)
		if n := followed.Load(); n != 0 {
			t.Fatalf("forwarded %d permission requests to a redirected origin", n)
		}
	})

	// Cancel while fetching permissions. The simulate loop must stop before any submission.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	visited := make(chan struct{})
	var once sync.Once
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(visited); cancel() })
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	cfg.Curator.URL, cfg.Observability.Addr = unavailable.URL, "127.0.0.1:0"
	path = writeCLIConfig(t, t.TempDir(), cfg)
	if err := runBot(ctx, path); err != nil {
		t.Fatal(err)
	}
	select {
	case <-visited:
	default:
		t.Fatal("simulate stopped before fetching the active permissions")
	}

	// A send-mode startup initializes the local nonce, then must drain cleanly
	// if the metrics listener cannot bind. No transaction can reach a relay.
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Mode = "send"
	cfg.Signer.Address = crypto.PubkeyToAddress(key.PublicKey).Hex()
	t.Setenv(cfg.Signer.KeyEnv, hex.EncodeToString(crypto.FromECDSA(key)))
	cfg.Chain.BundleRelayURLs = []string{rpcURL}
	cfg.Observability.Addr = strings.TrimPrefix(curator.URL, "http://")
	path = writeCLIConfig(t, t.TempDir(), cfg)
	if _, err := executeCLI(t, "run", "--config", path); err == nil || !strings.Contains(err.Error(), "observability listener failed") {
		t.Fatalf("send startup with occupied listener: %v", err)
	}
	t.Run("nonce unavailable", func(t *testing.T) {
		failNonce.Store(true)
		defer failNonce.Store(false)
		if _, err := executeCLI(t, "run", "--config", path); err == nil || !strings.Contains(err.Error(), "initialize transaction manager") {
			t.Fatalf("failed nonce initialization: %v", err)
		}
	})
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *config.Config)
		want   string
	}{
		{"missing signer", func(t *testing.T, cfg *config.Config) { t.Setenv(cfg.Signer.KeyEnv, "") }, "signer env variable is empty"},
		{"incorrect signer", func(_ *testing.T, cfg *config.Config) { cfg.Signer.Address = target.Hex() }, "signer key does not match"},
		{"missing relay identity", func(t *testing.T, cfg *config.Config) {
			cfg.Chain.BundleAuthKeyEnv = "MERKLE_TEST_MISSING_RELAY_AUTH"
			t.Setenv(cfg.Chain.BundleAuthKeyEnv, "")
		}, "bundle authentication key"},
		{"invalid relay URL", func(_ *testing.T, cfg *config.Config) { cfg.Chain.BundleRelayURLs = []string{"bad-relay"} }, "invalid bundle relay URL"},
		{"disabled mainnet routes", func(_ *testing.T, cfg *config.Config) { cfg.Chain.BundleRelayURLs = []string{} }, "mainnet sending requires a bundle route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := cfg
			tc.mutate(t, &input)
			path := writeCLIConfig(t, t.TempDir(), input)
			if _, err := executeCLI(t, "run", "--config", path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid send configuration: %v", err)
			}
		})
	}
}
