package recipes

import (
	"bytes"
	"context"
	"math/big"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
)

type authorityReader struct {
	Reader
	snapshot Snapshot
	sender   common.Address
	data     []byte
	result   []byte
	err      error
	reads    int
}

func (r *authorityReader) CallContract(_ context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	r.reads++
	if call.To == nil || *call.To != r.snapshot.Caller || block == nil || block.Uint64() != r.snapshot.BlockNumber || !bytes.Equal(call.Data, accessmanager.NewAccessManager().PackCanCall(r.sender, r.snapshot.Executor, [4]byte(r.data[:4]))) {
		return nil, errors.New("wrong pinned authority read")
	}
	return r.result, r.err
}

func TestRouteExecution(t *testing.T) {
	manager := accessmanager.NewAccessManager()
	for _, tc := range []struct {
		name                        string
		immediate                   bool
		delay                       uint32
		direct, malformed, rpcError bool
		want                        string
	}{
		{name: "manager", immediate: true},
		{name: "direct", direct: true},
		{name: "denied", want: "immediate"},
		{name: "delayed", delay: 60, want: "immediate"},
		{name: "malformed", malformed: true, want: "decode"},
		{name: "rpc", rpcError: true, want: "read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &authorityReader{snapshot: Snapshot{Executor: common.Address{1}, Caller: common.Address{2}, BlockNumber: 123}, sender: common.Address{3}, data: []byte{1, 2, 3, 4, 5}}
			if tc.direct {
				r.sender = r.snapshot.Caller
			}
			var err error
			r.result, err = manager.GetABI().Methods["canCall"].Outputs.Pack(tc.immediate, tc.delay)
			if err != nil {
				t.Fatal(err)
			}
			if tc.malformed {
				r.result = nil
			}
			if tc.rpcError {
				r.err = errors.New("unavailable")
			}
			call, err := RouteExecution(t.Context(), r, r.snapshot, r.sender, r.data)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.direct {
				if r.reads != 0 || call.Executor != r.snapshot.Executor || !bytes.Equal(call.Data, r.data) {
					t.Fatal("direct route changed")
				}
			} else {
				if r.reads != 1 || call.Executor != r.snapshot.Caller || !bytes.Equal(call.Data, manager.PackExecute(r.snapshot.Executor, r.data)) {
					t.Fatal("manager route changed")
				}
			}
		})
	}
}

func TestRouteExecutionRejectsInvalidIdentity(t *testing.T) {
	for _, field := range []string{"executor", "caller", "sender", "calldata"} {
		t.Run(field, func(t *testing.T) {
			snapshot := Snapshot{Executor: common.Address{1}, Caller: common.Address{2}}
			sender, data := common.Address{3}, []byte{1, 2, 3, 4}
			switch field {
			case "executor":
				snapshot.Executor = common.Address{}
			case "caller":
				snapshot.Caller = common.Address{}
			case "sender":
				sender = common.Address{}
			case "calldata":
				data = data[:3]
			}
			if _, err := RouteExecution(t.Context(), nil, snapshot, sender, data); err == nil {
				t.Fatal("invalid route accepted")
			}
		})
	}
}

func TestRouteExecutionBatchUsesExecuteGrant(t *testing.T) {
	manager := accessmanager.NewAccessManager()
	data := executorABI.PackExecute(nil, nil, nil, nil)
	batch, err := Multicall([][]byte{data, data})
	if err != nil {
		t.Fatal(err)
	}
	r := &authorityReader{snapshot: Snapshot{Executor: common.Address{1}, Caller: common.Address{2}, BlockNumber: 123}, sender: common.Address{3}, data: data}
	r.result, err = manager.GetABI().Methods["canCall"].Outputs.Pack(true, uint32(0))
	if err != nil {
		t.Fatal(err)
	}
	call, err := RouteExecution(t.Context(), r, r.snapshot, r.sender, batch)
	expected := manager.PackMulticall([][]byte{manager.PackExecute(r.snapshot.Executor, data), manager.PackExecute(r.snapshot.Executor, data)})
	if err != nil || r.reads != 1 || call.Executor != r.snapshot.Caller || !bytes.Equal(call.Data, expected) {
		t.Fatalf("wrong atomic forwarding: %v", err)
	}
}

type routedBatchReader struct {
	Reader
	call  ethereum.CallMsg
	block *big.Int
	reads int
}

func (r *routedBatchReader) CallContract(_ context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	r.call, r.block = call, block
	r.reads++
	return nil, nil
}

func TestBatchRoutedExecutions(t *testing.T) {
	manager := accessmanager.NewAccessManager()
	target, sender := common.Address{1}, common.Address{2}
	first := manager.PackExecute(common.Address{3}, []byte{1})
	second := manager.PackExecute(common.Address{4}, []byte{2})
	for _, tc := range []struct {
		name    string
		second  RoutedExecution
		wantErr string
	}{
		{name: "same manager", second: RoutedExecution{ExecutorCall{Executor: target, Data: second}, true}},
		{name: "different manager", second: RoutedExecution{ExecutorCall{Executor: common.Address{5}, Data: second}, true}, wantErr: "different execution routes"},
		{name: "different route", second: RoutedExecution{Call: ExecutorCall{Executor: target, Data: second}}, wantErr: "different execution routes"},
		{name: "non-execute selector", second: RoutedExecution{ExecutorCall{Executor: target, Data: manager.PackMulticall(nil)}, true}, wantErr: "non-execute call"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reader routedBatchReader
			block := big.NewInt(123)
			calls := []RoutedExecution{{ExecutorCall{Executor: target, Data: first}, true}, tc.second}
			result, err := BatchRoutedExecutions(t.Context(), &reader, calls, sender, block, 500_000)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || reader.reads != 0 {
					t.Fatalf("invalid route reached simulation: reads=%d, err=%v", reader.reads, err)
				}
				return
			}
			expected := manager.PackMulticall([][]byte{first, second})
			if err != nil || result.Executor != target || !bytes.Equal(result.Data, expected) {
				t.Fatalf("unexpected batch: %v", err)
			}
			msg := reader.call
			if reader.reads != 1 || msg.To == nil || *msg.To != target || msg.From != sender || msg.Gas != 500_000 || reader.block.Cmp(block) != 0 || !bytes.Equal(msg.Data, expected) {
				t.Fatal("batch was not simulated with the exact route, sender and gas")
			}
		})
	}
}
