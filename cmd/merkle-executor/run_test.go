package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/go-errors/errors"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/symbioticfi/merkle-executor/internal/config"
	erc20 "github.com/symbioticfi/merkle-executor/sdk/bindings/erc20"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/chain"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type serviceArtifact struct {
	ABI      abi.ABI
	Bytecode hexutil.Bytes
}

func loadServiceArtifact(t *testing.T, name string) serviceArtifact {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "sdk", "recipes", "testdata", "anvil", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		ABI      json.RawMessage
		Bytecode hexutil.Bytes
	}
	if err = json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	parsed, err := abi.JSON(bytes.NewReader(document.ABI))
	if err != nil {
		t.Fatal(err)
	}
	return serviceArtifact{ABI: parsed, Bytecode: document.Bytecode}
}

func servicePack(t *testing.T, contract serviceArtifact, method string, values ...any) []byte {
	t.Helper()
	encoded, err := contract.ABI.Pack(method, values...)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func startServiceAnvil(t *testing.T, ctx context.Context) (*ethclient.Client, string) {
	t.Helper()
	binary, err := exec.LookPath("anvil")
	if err != nil {
		t.Fatal("MERKLE_ANVIL_TEST requires anvil in PATH")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, binary, "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--chain-id", "31337", "--hardfork", "osaka", "--silent")
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
		if t.Failed() {
			t.Log(output.String())
		}
	})
	endpoint := fmt.Sprintf("http://127.0.0.1:%d", port)
	client, err := ethclient.DialContext(ctx, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if chainID, err := client.ChainID(ctx); err == nil {
			if chainID.Cmp(big.NewInt(31337)) != 0 {
				t.Fatal("unexpected local chain identity")
			}
			// Install the vendored fixture runtime at the official address so daemon
			// tests exercise the same fixed aggregate destination as production.
			runtime, err := client.CallContract(ctx, ethereum.CallMsg{Data: loadMerklArtifact(t, "Multicall3").Bytecode}, nil)
			if err != nil || len(runtime) == 0 {
				t.Fatal("Multicall3 fixture runtime unavailable", err)
			}
			if err := client.Client().CallContext(ctx, nil, "anvil_setCode", common.HexToAddress(config.StandardMulticall3), hexutil.Bytes(runtime)); err != nil {
				t.Fatal(err)
			}
			return client, endpoint
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-timer.C:
			t.Fatal("local Anvil startup timed out")
		case <-ticker.C:
		}
	}
}

// The fixed polling profile needs a stable head while checking ancestry. Mine
// exactly the required descendants after each included caller transaction.
func startServiceConfirmationMining(t *testing.T, ctx context.Context, client *ethclient.Client, caller common.Address) {
	t.Helper()
	mining, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		var confirmedNonce uint64
		for {
			select {
			case <-mining.Done():
				return
			case <-ticker.C:
				nonce, err := client.NonceAt(mining, caller, nil)
				if err != nil {
					if mining.Err() == nil {
						t.Error(err)
					}
					return
				}
				if nonce <= confirmedNonce {
					continue
				}
				for range config.DefaultConfirmations {
					if err := client.Client().CallContext(mining, nil, "evm_mine"); err != nil {
						if mining.Err() == nil {
							t.Error(err)
						}
						return
					}
				}
				confirmedNonce = nonce
			}
		}
	}()
	t.Cleanup(func() { stop(); <-done })
}

func serviceSeedTransaction(t *testing.T, ctx context.Context, client *ethclient.Client, from common.Address, to *common.Address, calldata []byte, gasBudget ...uint64) *types.Receipt {
	t.Helper()
	gas := uint64(12_000_000)
	if len(gasBudget) != 0 {
		gas = gasBudget[0]
	}
	args := map[string]any{"from": from, "gas": hexutil.Uint64(gas), "data": hexutil.Bytes(calldata)}
	if to != nil {
		args["to"] = *to
	}
	var hash common.Hash
	if err := client.Client().CallContext(ctx, &hash, "eth_sendTransaction", args); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		receipt, err := client.TransactionReceipt(ctx, hash)
		if err == nil {
			if receipt.Status != types.ReceiptStatusSuccessful {
				t.Fatal("local fixture setup reverted")
			}
			return receipt
		}
		if !errors.Is(err, ethereum.NotFound) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

// Inspect the real local transaction rather than relying on a runtime checkpoint.
func serviceTransaction(t *testing.T, ctx context.Context, client *ethclient.Client, caller common.Address, nonce uint64) *types.Transaction {
	t.Helper()
	head, err := client.BlockNumber(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for number := head; ; number-- {
		block, err := client.BlockByNumber(ctx, new(big.Int).SetUint64(number))
		if err != nil {
			t.Fatal(err)
		}
		for _, tx := range block.Transactions() {
			if tx.Nonce() != nonce {
				continue
			}
			from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			if err != nil || from != caller {
				continue
			}
			receipt, err := client.TransactionReceipt(ctx, tx.Hash())
			if err != nil || receipt.BlockHash != block.Hash() || receipt.Status != types.ReceiptStatusSuccessful {
				t.Fatalf("local execution is not canonically successful: %v", err)
			}
			return tx
		}
		if number == 0 {
			break
		}
	}
	t.Fatalf("missing local transaction for caller %s nonce %d", caller, nonce)
	return nil
}

type localBundleRPC struct{ anvil *ethclient.Client }

func (r localBundleRPC) SendBundle(ctx context.Context, bundle struct {
	Transactions []hexutil.Bytes `json:"txs"`
}) (common.Hash, error) {
	for _, raw := range bundle.Transactions {
		var tx types.Transaction
		if err := tx.UnmarshalBinary(raw); err != nil {
			return common.Hash{}, err
		}
		if err := r.anvil.SendTransaction(ctx, &tx); err != nil {
			return common.Hash{}, err
		}
	}
	return common.Hash{1}, nil
}

func localBundleRelay(t *testing.T, client *ethclient.Client) string {
	t.Helper()
	relay := rpc.NewServer()
	if err := relay.RegisterName("eth", localBundleRPC{client}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(relay)
	t.Cleanup(relay.Stop)
	t.Cleanup(server.Close)
	return server.URL
}

func serviceKeeper(t *testing.T, ctx context.Context, path string, client *http.Client) *keeper.Keeper {
	t.Helper()
	env, err := openEnvironment(ctx, path, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.close)
	k, manager, err := newKeeper(env, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	stopSender, err := startTransactionManager(ctx, manager)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopSender)
	return k
}

func TestKeeperConstructionLeavesTransactionStartupToHost(t *testing.T) {
	for _, mode := range []string{"simulate", "send"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testCLIConfig("")
			cfg.Mode = mode
			t.Setenv(cfg.Signer.KeyEnv, strings.Repeat("0", 63)+"1")
			env := &environment{cfg: &cfg, client: new(chain.Client), planner: &keeper.Planner{ChainID: big.NewInt(1), Caller: common.HexToAddress("0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf")}, log: logr.Discard()}
			// The client has no connection: construction cannot perform RPC or start workers.
			reg := prometheus.NewRegistry()
			k, manager, err := newKeeper(env, reg)
			if err != nil {
				t.Fatal(err)
			}
			if (manager != nil) != (mode == "send") || (k.Sender != nil) != (mode == "send") {
				t.Fatal("transaction sender does not match configured mode")
			}
			if manager != nil && (manager.Available() || k.Sender.Busy()) {
				t.Fatal("keeper construction started or admitted transaction work")
			}
			if mode == "send" {
				if _, _, err := newKeeper(env, reg); err == nil || !strings.Contains(err.Error(), "register transaction metrics") {
					t.Fatalf("duplicate sender metrics: %v", err)
				}
				env.planner.ChainID = nil
				if _, _, err := newKeeper(env, reg); err == nil || !strings.Contains(err.Error(), "configure transaction manager") {
					t.Fatalf("invalid sender chain: %v", err)
				}
			}
		})
	}
}

func requireSentStatus(t *testing.T, ctx context.Context, client *http.Client, url string) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct {
		Automations []struct {
			State string
			Sent  *struct{ Hash common.Hash }
		}
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	for _, one := range body.Automations {
		if one.State == "runs" && one.Sent != nil && one.Sent.Hash != (common.Hash{}) {
			return
		}
	}
	t.Fatalf("status doesn't say what was sent: %+v", body)
}

// Stop the continuous daemon only after its public metrics report the expected work.
func runService(t *testing.T, ctx context.Context, path, outcome string, count int) {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Observability.Addr = listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	writeCLIConfig(t, filepath.Dir(path), *cfg)
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = runBot(run, path)
		close(done)
	}()
	defer func() { stop(); <-done }()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			t.Fatalf("daemon stopped before observing %s: %v", outcome, runErr)
		case <-ctx.Done():
			t.Fatalf("daemon did not report %s: %v", outcome, ctx.Err())
		case <-ticker.C:
			request, err := http.NewRequestWithContext(run, http.MethodGet, "http://"+cfg.Observability.Addr+"/metrics", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				continue
			}
			data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
			closeErr := response.Body.Close()
			if readErr != nil || closeErr != nil {
				t.Fatalf("read daemon metrics: %v / %v", readErr, closeErr)
			}
			total := float64(0)
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.HasPrefix(line, "merkle_executor_iterations_total{") || (!strings.Contains(line, "outcome="+strconv.Quote(outcome)) && !strings.Contains(line, `outcome="error"`)) {
					continue
				}
				_, raw, found := strings.Cut(line, "} ")
				value, err := strconv.ParseFloat(raw, 64)
				if !found || err != nil {
					t.Fatalf("invalid iteration metric %q", line)
				}
				if outcome != "error" && strings.Contains(line, `outcome="error"`) {
					if value != 0 {
						t.Fatalf("daemon reported an iteration failure: %s", line)
					}
					continue
				}
				total += value
			}
			if total >= float64(count) {
				if cfg.Mode == "send" && outcome == "ok" {
					requireSentStatus(t, run, client, "http://"+cfg.Observability.Addr+"/status")
				}
				stop()
				<-done
				if runErr != nil {
					t.Fatalf("daemon cancellation after %s: %v", outcome, runErr)
				}
				return
			}
		}
	}
}

func servicePendingTransaction(t *testing.T, ctx context.Context, client *ethclient.Client, caller common.Address) *types.Transaction {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var content struct {
			Pending map[string]map[string]*types.Transaction
		}
		if err := client.Client().CallContext(ctx, &content, "txpool_content"); err != nil {
			t.Fatal(err)
		}
		for address, transactions := range content.Pending {
			if !strings.EqualFold(address, caller.Hex()) {
				continue
			}
			for _, tx := range transactions {
				return tx
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("caller has no pending local transaction", ctx.Err())
		case <-poll.C:
		}
	}
}

func serviceRecipe(t *testing.T, leaf common.Hash, token, account common.Address) recipes.Recipe {
	t.Helper()
	result := func(index int64) *big.Int {
		return new(big.Int).Or(new(big.Int).Lsh(big.NewInt(2), 216), big.NewInt(index))
	}
	input := new(big.Int).Lsh(big.NewInt(1), 216)
	query := issuerStep(t, 0, []string{"address", "bytes", "uint256[]", "uint256"}, token, erc20.NewERC20().PackBalanceOf(account), []*big.Int{}, new(big.Int))[1:]
	return recipes.Recipe{Queries: [][]byte{query}, Steps: [][]byte{
		issuerStep(t, recipes.Read, []string{"uint256"}, new(big.Int)),
		issuerStep(t, recipes.Min, []string{"uint256", "uint256"}, result(0), big.NewInt(17)),
		issuerStep(t, recipes.Equal, []string{"uint256", "uint256"}, input, result(1)),
		issuerStep(t, recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, big.NewInt(1), [][32]byte{leaf}, [][]*big.Int{{new(big.Int).Or(new(big.Int).Lsh(big.NewInt(36), 224), input)}}),
	}}
}

func TestAnvilServicePlanAndSend(t *testing.T) {
	if os.Getenv("MERKLE_ANVIL_TEST") != "1" {
		t.Skip("set MERKLE_ANVIL_TEST=1 for full local service integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client, endpoint := startServiceAnvil(t, ctx)
	var localAccounts []common.Address
	if err := client.Client().CallContext(ctx, &localAccounts, "eth_accounts"); err != nil || len(localAccounts) < 2 {
		t.Fatalf("local accounts unavailable: %v", err)
	}
	owner, recipient := localAccounts[0], localAccounts[1]
	accountArtifact := loadServiceArtifact(t, "FixtureAccount")
	tokenArtifact := loadServiceArtifact(t, "FixtureToken")
	executorArtifact := loadServiceArtifact(t, "RecipeExecutor")
	accountAddress := serviceSeedTransaction(t, ctx, client, owner, nil, accountArtifact.Bytecode).ContractAddress
	tokenAddress := serviceSeedTransaction(t, ctx, client, owner, nil, tokenArtifact.Bytecode).ContractAddress
	constructor := servicePack(t, executorArtifact, "", owner, accountAddress)
	executorAddress := serviceSeedTransaction(t, ctx, client, owner, nil, append(bytes.Clone(executorArtifact.Bytecode), constructor...)).ContractAddress

	// Generate an ephemeral test-only signer and fund it exclusively in this local
	// node. No existing user key or configured external RPC is read by the test.
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	caller := crypto.PubkeyToAddress(key.PublicKey)
	if err = client.Client().CallContext(ctx, nil, "anvil_setBalance", caller, "0xde0b6b3a7640000"); err != nil {
		t.Fatal(err)
	}
	tokenABI, executorABI := erc20.NewERC20(), executor.NewRecipeExecutor()
	transfer := tokenABI.PackTransfer(recipient, new(big.Int))
	mask := make([]byte, len(transfer))
	for index := 36; index < len(mask); index++ {
		mask[index] = 0xff
	}
	leaf := recipes.Leaf{Target: tokenAddress, Value: new(big.Int), Data: transfer, DataMask: mask}
	leaf.Hash, err = recipes.HashLeaf(leaf)
	if err != nil {
		t.Fatal(err)
	}
	serviceSeedTransaction(t, ctx, client, owner, &accountAddress, servicePack(t, accountArtifact, "configure", leaf.Hash, [][32]byte{leaf.Hash}, executorAddress))
	serviceSeedTransaction(t, ctx, client, owner, &tokenAddress, servicePack(t, tokenArtifact, "mint", accountAddress, big.NewInt(1000)))
	serviceSeedTransaction(t, ctx, client, owner, &executorAddress, executorABI.PackSetCaller(caller))
	recipe := serviceRecipe(t, leaf.Hash, tokenAddress, accountAddress)
	serviceSeedTransaction(t, ctx, client, owner, &executorAddress, executorABI.PackSetRecipe(recipe.Queries, recipe.Steps))

	directory := t.TempDir()
	cfg := testCLIConfig(directory)
	cfg.Mode, cfg.Chain.RPCURL, cfg.Signer.Address = "send", endpoint, caller.Hex()
	cfg.Strategies[0] = strings.ToLower(executorAddress.Hex())
	permission, err := json.Marshal(map[string]any{"root": leaf.Hash.Hex(), "chainId": 31337, "adapter": recipient.Hex(), "vault": owner.Hex(), "actions": []any{}, "leaves": []any{map[string]any{"hash": leaf.Hash.Hex(), "target": tokenAddress.Hex(), "value": "zero", "data": hexutil.Encode(transfer), "dataMask": hexutil.Encode(mask), "proof": []string{}}}})
	if err != nil {
		t.Fatal(err)
	}
	permission = servicePermissionCertificate(t, permission, accountAddress, accountAddress)
	var curatorCalls atomic.Int32
	var curatorUnavailable atomic.Bool
	var wrongPermissionChain atomic.Bool
	var changeRootDuringHTTP atomic.Bool
	permissionServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		curatorCalls.Add(1)
		if r.URL.Path != "/api/v1/merkle/"+strings.ToLower(accountAddress.Hex())+"/"+leaf.Hash.Hex() || r.URL.RawQuery != "" {
			t.Error("wrong active-root request")
		}
		if curatorUnavailable.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if changeRootDuringHTTP.Swap(false) {
			serviceSeedTransaction(t, ctx, client, owner, &accountAddress, servicePack(t, accountArtifact, "configure", common.HexToHash("0x999"), [][32]byte{leaf.Hash}, executorAddress))
		}
		if wrongPermissionChain.Load() {
			_, _ = w.Write(bytes.Replace(permission, []byte(`"chainId":31337`), []byte(`"chainId":1`), 1))
			return
		}
		_, _ = w.Write(permission)
	}))
	defer permissionServer.Close()
	cfg.Curator.URL = permissionServer.URL + "/api/v1"
	for name, mutate := range map[string]func(*config.Config){
		"chain":  func(c *config.Config) { c.Chain.ChainID++ },
		"caller": func(c *config.Config) { c.Signer.Address = owner.Hex() },
	} {
		invalid := cfg
		invalid.Strategies = append([]string(nil), cfg.Strategies...)
		mutate(&invalid)
		invalidPath := writeCLIConfig(t, directory, invalid)
		if err = planBot(ctx, invalidPath, new(bytes.Buffer)); err == nil {
			t.Fatalf("plan accepted wrong %s identity", name)
		}
	}
	cfg.Signer.Address = ""
	path := writeCLIConfig(t, directory, cfg)
	var expectedCalldata []byte
	for _, invalidKey := range []string{"invalid-test-key-that-plan-must-ignore", ""} {
		t.Setenv(cfg.Signer.KeyEnv, invalidKey)
		var output bytes.Buffer
		if err = planBot(ctx, path, &output); err != nil {
			t.Fatalf("plan read signer or failed: %v", err)
		}
		var response struct {
			Plan keeper.ExecutionPlan `json:"plan"`
		}
		if err = json.Unmarshal(output.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		plan := response.Plan.Members[0].Plan
		expectedCalldata = bytes.Clone(plan.Calldata)
		exists := response.Plan.Members[0].Name == cfg.Strategies[0]
		if !exists || plan.Snapshot.Account != accountAddress || plan.Snapshot.Caller != caller || plan.Snapshot.Root != leaf.Hash || len(plan.Calldata) < 4 || len(plan.Outputs) != 6 || plan.Results[0] != "1000" || plan.Results[1] != "17" {
			t.Fatal("plan lost configuration, provider output or transaction")
		}
	}
	if _, err = os.Stat(filepath.Join(directory, "state")); !os.IsNotExist(err) {
		t.Fatalf("plan created signing state: %v", err)
	}
	if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 0 {
		t.Fatalf("plan sent a transaction: nonce=%d / %v", nonce, err)
	}

	mismatchedKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(cfg.Signer.KeyEnv, hex.EncodeToString(crypto.FromECDSA(mismatchedKey)))
	if err := runBot(ctx, path); err == nil {
		t.Fatal("send accepted a key that is not executor caller")
	}
	if _, err := os.Stat(filepath.Join(directory, "state")); !os.IsNotExist(err) {
		t.Fatal("caller mismatch created durable state", err)
	}

	// Failed curator acquisition/validation must stop the real send path before
	// signing or nonce ownership. A changed root during HTTP must also fail the
	// existing fresh metadata guard; restore only the ephemeral fixture afterward.
	t.Setenv(cfg.Signer.KeyEnv, hex.EncodeToString(crypto.FromECDSA(key)))
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg.Observability.Addr = occupied.Addr().String()
	path = writeCLIConfig(t, directory, cfg)
	if err = runBot(ctx, path); err == nil || !strings.Contains(err.Error(), "observability listener failed") {
		t.Fatalf("listener startup failure did not stop before signing: %v", err)
	}
	if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 0 {
		t.Fatalf("listener startup failure submitted a transaction: nonce=%d / %v", nonce, err)
	}
	cfg.Observability.Addr = ""
	path = writeCLIConfig(t, directory, cfg)
	for _, failure := range []string{"HTTP503", "wrong chain", "root during HTTP"} {
		curatorUnavailable.Store(failure == "HTTP503")
		wrongPermissionChain.Store(failure == "wrong chain")
		k := serviceKeeper(t, ctx, path, nil)
		changeRootDuringHTTP.Store(failure == "root during HTTP")
		if err = k.Tick(ctx); err == nil {
			t.Fatalf("send accepted curator failure %s", failure)
		}
		if nonce, e := client.NonceAt(ctx, caller, nil); e != nil || nonce != 0 {
			t.Fatalf("source failure submitted nonce%d: %v", nonce, e)
		}

		raw, e := client.CallContract(ctx, ethereum.CallMsg{To: &tokenAddress, Data: tokenABI.PackBalanceOf(recipient)}, nil)
		if e != nil || new(big.Int).SetBytes(raw).Sign() != 0 {
			t.Fatal("source failure transferred funds")
		}
		if failure == "root during HTTP" {
			serviceSeedTransaction(t, ctx, client, owner, &accountAddress, servicePack(t, accountArtifact, "configure", leaf.Hash, [][32]byte{leaf.Hash}, executorAddress))
		}
	}
	curatorUnavailable.Store(false)
	wrongPermissionChain.Store(false)

	// Finality requires descendants after inclusion; mine local empty blocks while
	// the real sender confirms the signed transaction.
	startServiceConfirmationMining(t, ctx, client, caller)
	t.Setenv(cfg.Signer.KeyEnv, hex.EncodeToString(crypto.FromECDSA(key)))
	runService(t, ctx, path, "ok", 1)
	transaction := serviceTransaction(t, ctx, client, caller, 0)
	signedBy, err := types.Sender(types.LatestSignerForChainID(big.NewInt(31337)), transaction)
	if err != nil || signedBy != caller || transaction.To() == nil || *transaction.To() != executorAddress || !bytes.Equal(transaction.Data(), expectedCalldata) || transaction.Nonce() != 0 {
		t.Fatalf("sender/transaction differs from prepared plan: %v", err)
	}
	for address, expected := range map[common.Address]int64{accountAddress: 983, recipient: 17} {
		raw, err := client.CallContract(ctx, ethereum.CallMsg{To: &tokenAddress, Data: tokenABI.PackBalanceOf(address)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		balance, err := tokenABI.UnpackBalanceOf(raw)
		if err != nil || balance.Int64() != expected {
			t.Fatalf("post-execution balance expected %d: %v / %v", expected, balance, err)
		}
	}
	permissionRequests := curatorCalls.Load()
	curatorUnavailable.Store(true)
	if err = serviceKeeper(t, ctx, path, nil).Tick(ctx); err == nil {
		t.Fatal("fresh runtime bypassed unavailable permission source")
	}
	if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 1 || curatorCalls.Load() <= permissionRequests {
		t.Fatalf("fresh runtime failed to revalidate current state: nonce=%d / %v", nonce, err)
	}
	curatorUnavailable.Store(false)
	if err = client.Client().CallContext(ctx, nil, "evm_setAutomine", false); err != nil {
		t.Fatal(err)
	}
	stopping, stop := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer stop()
	stopped := make(chan struct{})
	var stopErr error
	go func() {
		defer close(stopped)
		stopErr = runBot(stopping, path)
	}()
	defer func() { stop(); <-stopped }()
	<-stopping.Done()
	select {
	case <-stopped:
		t.Fatalf("daemon stopped before draining accepted transaction: %v", stopErr)
	default:
	}
	pending := servicePendingTransaction(t, ctx, client, caller)
	if pending.Nonce() != 1 {
		t.Fatal("cancellation changed or lost pending transaction identity")
	}
	if err = client.Client().CallContext(ctx, nil, "evm_mine"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("accepted transaction did not drain", ctx.Err())
	}
	if !errors.Is(stopErr, context.DeadlineExceeded) || !strings.Contains(stopErr.Error(), "pending work") {
		t.Fatalf("cancellation silently abandoned pending keeper work: %v", stopErr)
	}
	if tx := serviceTransaction(t, ctx, client, caller, 1); tx.Hash() != pending.Hash() {
		t.Fatal("shutdown drain changed the owned transaction")
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 || entries[0].Name() != "keeper.yaml" {
		t.Fatalf("runtime wrote local state: entries=%v error=%v", entries, err)
	}
}

// Match the generic backend certificate wire shape; call proofs remain independently verified.
func servicePermissionCertificate(t *testing.T, raw []byte, adapter, account common.Address) []byte {
	t.Helper()
	var metadata map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&metadata); err != nil {
		t.Fatal(err)
	}
	if leaves, ok := metadata["leaves"]; ok {
		metadata["calls"] = leaves
		delete(metadata, "leaves")
	}
	metadata["adapter"], metadata["account"] = strings.ToLower(adapter.Hex()), strings.ToLower(account.Hex())
	hashes := []string{}
	for _, call := range metadata["calls"].([]any) {
		hashes = append(hashes, call.(map[string]any)["hash"].(string))
	}
	sort.Strings(hashes)
	body, err := json.Marshal(map[string]any{"bundle": map[string]any{"chainId": metadata["chainId"], "adapter": metadata["adapter"], "account": metadata["account"], "root": metadata["root"], "leaves": hashes, "metadata": metadata}, "bundleHash": common.Hash{}.Hex(), "signer": account.Hex(), "signature": "0x", "deadline": "1800000000", "createdAt": "2026-10-20T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	return body
}
