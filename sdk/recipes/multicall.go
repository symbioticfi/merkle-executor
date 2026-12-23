package recipes

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"math/big"
	"strings"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

//go:embed lens/BatchSimulation.json
var batchArtifact []byte
var batchRuntime = artifactRuntime(batchArtifact)

var batchArguments = Arguments("bytes[]")

// artifactRuntime decodes an embedded eth_call-only runtime checked by verify-lens.
func artifactRuntime(raw []byte) []byte {
	var artifact struct {
		Runtime hexutil.Bytes `json:"runtime"`
	}
	if err := json.Unmarshal(raw, &artifact); err != nil || len(artifact.Runtime) == 0 {
		panic("invalid embedded runtime artifact")
	}
	return artifact.Runtime
}

// BatchReader adds original bytecode and eth_call-only code overrides to the
// ordinary pinned recipe reader. The chain client implements it directly.
type BatchReader interface {
	Reader
	provider.CodeOverrideReader
	contractCodeReader
}

type contractCodeReader interface {
	CodeAt(context.Context, common.Address, *big.Int) ([]byte, error)
}

const batchProbeOverhead = uint64(8_000_000)

// A rejected extension does not invalidate its already simulated prefix.
// Transport and decoding failures must never be treated as an idle recipe.
type batchBoundary struct{ cause error }

func (e *batchBoundary) Error() string { return "candidate batch is not executable" }
func (e *batchBoundary) Unwrap() error { return e.cause }

func simulationFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var rpcError interface{ ErrorCode() int }
	if errors.As(err, &rpcError) && rpcError.ErrorCode() == 3 {
		return &batchBoundary{err}
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		message := strings.ToLower(cause.Error())
		for _, limit := range []string{"out of gas", "gas required exceeds allowance", "exceeds block gas limit"} {
			if strings.Contains(message, limit) {
				return &batchBoundary{err}
			}
		}
	}
	return errors.New("batch simulation RPC failed")
}

// Multicall preserves the order and original execute bytes. All entries execute
// on the same executor with the same caller; failure reverts the whole batch.
// It cannot encode management calls, nested batches or different recipes.
func Multicall(calls [][]byte) ([]byte, error) {
	if _, err := validateMulticall(calls, nil); err != nil {
		return nil, err
	}
	return packMulticall(calls)
}

func packMulticall(calls [][]byte) ([]byte, error) {
	return executorABI.GetABI().Pack("multicall", calls)
}

// When provided, executions receives the decoded members for result validation.
func validateMulticall(calls [][]byte, executions []execution) (common.Hash, error) {
	if len(calls) == 0 {
		return common.Hash{}, errors.New("executor batch requires at least one execution")
	}
	var hash common.Hash
	for i, call := range calls {
		decoded, err := decodeExecution(call)
		if err != nil {
			return common.Hash{}, err
		}
		h, err := HashRecipe(decoded.recipe)
		if err != nil {
			return common.Hash{}, err
		}
		if i > 0 && h != hash {
			return common.Hash{}, errors.New("executor batch contains different recipes")
		}
		hash = h
		if executions != nil {
			executions[i] = decoded
		}
	}
	return hash, nil
}

// execution is one structurally valid executor execute call.
type execution struct {
	recipe     Recipe
	inputs     []*big.Int
	runtime    [][]byte
	inspection Inspection
	minimum    uint64
}

func decodeExecution(call []byte) (execution, error) {
	method := executorABI.GetABI().Methods["execute"]
	if len(call) < 4 || !bytes.Equal(call[:4], method.ID) {
		return execution{}, errors.New("expected executor execute calldata")
	}
	values, err := method.Inputs.Unpack(call[4:])
	if err != nil {
		return execution{}, errors.New("invalid executor execute calldata")
	}
	e := execution{recipe: Recipe{Queries: values[0].([][]byte), Steps: values[1].([][]byte)}, inputs: values[2].([]*big.Int), runtime: values[3].([][]byte)}
	if e.inspection, err = Inspect(e.recipe); err != nil {
		return execution{}, err
	}
	if len(e.runtime) != len(e.inspection.Slots) {
		return execution{}, errors.New("execution runtime slot count mismatch")
	}
	return e, nil
}

// stepResults decodes execute's per-step numerical results.
func stepResults(returned []byte, steps int) ([]*big.Int, error) {
	values, err := executorABI.UnpackExecute(returned)
	if err != nil || len(values) != steps {
		return nil, errors.New("invalid full execution result")
	}
	return values, nil
}

// executionResults pairs every execute in calldata with its simulated return bytes.
func executionResults(calldata, returned []byte) ([][]byte, [][]byte, error) {
	if !isMulticall(calldata) {
		return [][]byte{calldata}, [][]byte{returned}, nil
	}
	calls, err := batchCalls(calldata)
	if err != nil {
		return nil, nil, err
	}
	values, err := batchArguments.Unpack(returned)
	if err != nil {
		return nil, nil, errors.New("invalid batch simulation result")
	}
	results := values[0].([][]byte)
	if len(calls) != len(results) {
		return nil, nil, errors.New("batch simulation result count mismatch")
	}
	return calls, results, nil
}

func isMulticall(call []byte) bool {
	return len(call) >= 4 && bytes.Equal(call[:4], executorABI.GetABI().Methods["multicall"].ID)
}

func batchCalls(call []byte) ([][]byte, error) {
	decoded, err := executorABI.GetABI().Methods["multicall"].Inputs.Unpack(call[4:])
	if err != nil {
		return nil, errors.New("invalid executor multicall calldata")
	}
	calls := decoded[0].([][]byte)
	if _, err = validateMulticall(calls, nil); err != nil {
		return nil, err
	}
	return calls, nil
}

// SimulateBatch obtains each execute result in one temporary EVM state. It also
// runs the exact multicall against the unchanged contract; only that calldata
// may be submitted. No helper contract is deployed on-chain.
func SimulateBatch(ctx context.Context, reader BatchReader, snapshot Snapshot, calls [][]byte, gas uint64) ([][]byte, error) {
	executions := make([]execution, len(calls))
	hash, err := validateMulticall(calls, executions)
	if err != nil {
		return nil, err
	}
	if err = checkBatchProbe(snapshot, hash, gas); err != nil {
		return nil, err
	}
	calldata, err := packMulticall(calls)
	if err != nil {
		return nil, err
	}
	return simulateBatch(ctx, reader, snapshot, calldata, calls, gas, nil, func(results [][]byte) error {
		for i, result := range results {
			if _, err := executions[i].work(result); err != nil {
				return err
			}
		}
		return nil
	})
}

func originalExecutorRuntime(ctx context.Context, reader BatchReader, snapshot Snapshot) ([]byte, error) {
	code, err := reader.CodeAt(ctx, snapshot.Executor, new(big.Int).SetUint64(snapshot.BlockNumber))
	if err != nil {
		return nil, errors.New("read original executor runtime failed")
	}
	if len(code) == 0 || len(code) > 24576 {
		return nil, errors.New("invalid executor runtime size")
	}
	return code, nil
}

func simulateBatch(ctx context.Context, reader BatchReader, snapshot Snapshot, calldata []byte, calls [][]byte, gas uint64, code []byte, validate func([][]byte) error) ([][]byte, error) {
	var results [][]byte
	var err error
	forwarded := snapshot.forwarded()
	if forwarded {
		results, err = simulateForwarded(ctx, reader, snapshot, calldata, calls, gas)
	} else {
		results, err = simulateDirectBatch(ctx, reader, snapshot, calls, gas, code)
	}
	if err != nil {
		return nil, err
	}
	if len(results) != len(calls) {
		return nil, errors.New("stateful batch result count mismatch")
	}
	if err = validate(results); err != nil {
		return nil, err
	}
	if !forwarded {
		block := new(big.Int).SetUint64(snapshot.BlockNumber)
		if _, err = reader.CallContract(ctx, ethereum.CallMsg{From: snapshot.Caller, To: &snapshot.Executor, Data: calldata, Gas: gas}, block); err != nil {
			return nil, simulationFailure(ctx, err)
		}
	}
	return results, nil
}

func simulateDirectBatch(ctx context.Context, reader BatchReader, snapshot Snapshot, calls [][]byte, gas uint64, code []byte) ([][]byte, error) {
	block := new(big.Int).SetUint64(snapshot.BlockNumber)
	if code == nil {
		var err error
		code, err = originalExecutorRuntime(ctx, reader, snapshot)
		if err != nil {
			return nil, err
		}
	}
	args, err := Arguments("bytes", "bytes[]").Pack(code, calls)
	if err != nil {
		return nil, err
	}
	data := append(crypto.Keccak256([]byte("simulate(bytes,bytes[])"))[:4], args...)
	// The probe creates one runtime copy. Its overhead is not part of the real
	// transaction budget, which the unchanged multicall enforces separately.
	if gas > ^uint64(0)-batchProbeOverhead {
		return nil, errors.New("batch gas budget overflows probe allowance")
	}
	raw, err := reader.CallContractWithCode(ctx, ethereum.CallMsg{From: snapshot.Caller, To: &snapshot.Executor, Data: data, Gas: gas + batchProbeOverhead}, block, batchRuntime)
	if err != nil {
		return nil, simulationFailure(ctx, err)
	}
	values, err := batchArguments.Unpack(raw)
	if err != nil {
		return nil, errors.New("invalid stateful batch result")
	}
	return values[0].([][]byte), nil
}

func checkBatchProbe(snapshot Snapshot, hash common.Hash, gas uint64) error {
	if gas == 0 {
		return errors.New("batch simulation requires a transaction gas budget")
	}
	if hash != snapshot.RecipeHash {
		return errors.New("batch recipe differs from authenticated snapshot")
	}
	return nil
}

// BatchExecution extends a prepared execution while its live actions make
// progress and the complete transaction simulates. Runtime-input recipes remain
// single executions: external values cannot be reused after state changes.
// Exponential growth and bounded prefix search avoid replaying lengths 1..N.
// A reverted extension, gas limit or idle gate ends the batch; RPC failures fail
// preparation. The final selected bytes always receive an exact simulation.
func BatchExecution(ctx context.Context, reader BatchReader, snapshot Snapshot, call []byte, gas uint64) ([]byte, error) {
	decoded, err := decodeExecution(call)
	if err != nil {
		return nil, err
	}
	decoded.minimum = snapshot.MinimumMove
	if len(decoded.inputs) != 0 || len(decoded.inspection.Inputs) != 0 {
		return bytes.Clone(call), nil
	}
	hash, err := HashRecipe(decoded.recipe)
	if err != nil {
		return nil, err
	}
	if err = checkBatchProbe(snapshot, hash, gas); err != nil {
		return nil, err
	}
	var code []byte
	if !snapshot.forwarded() {
		code, err = originalExecutorRuntime(ctx, reader, snapshot)
		if err != nil {
			return nil, err
		}
	}
	finish := func(count int) ([]byte, error) {
		calls := repeatedCalls(call, count)
		data, err := compactBatch(calls)
		if err != nil {
			return nil, err
		}
		if err = callRouted(ctx, reader, snapshot, data, gas); err != nil {
			return nil, err
		}
		return data, nil
	}
	count, good, upper := 1, 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		calls := repeatedCalls(call, count)
		calldata := call
		if !snapshot.forwarded() || count > 1 {
			calldata, err = packMulticall(calls)
			if err != nil {
				return nil, err
			}
		}
		var selected int
		var stopped bool
		_, err = simulateBatch(ctx, reader, snapshot, calldata, calls, gas, code, func(results [][]byte) error {
			var err error
			selected, stopped, err = repetitionBoundary(decoded, results)
			return err
		})
		if err != nil {
			if !BatchRejected(err) || good == 0 {
				return nil, err
			}
			upper = count
		} else {
			if stopped {
				if selected == 0 {
					return nil, provider.ErrNotReady
				}
				return finish(selected)
			}
			good = count
		}
		if upper != 0 {
			if upper-good == 1 {
				return finish(good)
			}
			count = good + (upper-good)/2
		} else {
			if good > int(^uint(0)>>1)/2 {
				return finish(good)
			}
			count = 2 * good
		}
	}
}

func repeatedCalls(call []byte, count int) [][]byte {
	calls := make([][]byte, count)
	for i := range calls {
		calls[i] = call
	}
	return calls
}

func repetitionBoundary(decoded execution, results [][]byte) (int, bool, error) {
	selected, stopped := len(results), false
	seen := make(map[string]bool, len(results))
	for i, raw := range results {
		work, err := decoded.work(raw)
		if err != nil {
			return 0, false, err
		}
		// An idle or duplicate result limits the selected prefix. Every
		// remaining result must still be structurally valid.
		if stopped {
			continue
		}
		// Approval maintenance alone cannot justify another financial cycle.
		if work != actionWork || seen[string(raw)] {
			selected, stopped = i, true
			if i == 0 && work == approvalWork {
				selected = 1
			}
			continue
		}
		seen[string(raw)] = true
	}
	return selected, stopped, nil
}

func compactBatch(calls [][]byte) ([]byte, error) {
	if len(calls) == 1 {
		return bytes.Clone(calls[0]), nil
	}
	return packMulticall(calls)
}
