package recipes

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
)

// The getters and role reads use the same pinned chain as discovery. The outer
// envelope may omit return data; the code override supplies the ordered results.
type preparedRouteFixture struct {
	*preparedReader
	t             *testing.T
	mode          string
	count         int
	exact, probes int
}

func (f *preparedRouteFixture) CodeAt(_ context.Context, _ common.Address, block *big.Int) ([]byte, error) {
	if block.Uint64() != 11 {
		f.t.Fatal("code read used a different pin", block)
	}
	switch f.mode {
	case "code unavailable":
		return nil, errors.New("unavailable")
	case "no delegation":
		return []byte{1}, nil
	case "empty implementation":
		return types.AddressToDelegation(common.Address{}), nil
	}
	return types.AddressToDelegation(common.Address{99}), nil
}

func (f *preparedRouteFixture) CallContract(_ context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	if block.Uint64() != 11 {
		f.t.Fatal("envelope used another block", block)
	}
	manager := accessmanager.NewAccessManager().GetABI()
	support := delegatedABI.GetABI().Methods["supportsExecutionMode"]
	switch {
	case bytes.HasPrefix(call.Data, manager.Methods["canCall"].ID):
		return manager.Methods["canCall"].Outputs.Pack(f.mode != "delayed grant", uint32(0))
	case bytes.HasPrefix(call.Data, support.ID):
		if f.mode == "mode unavailable" {
			return nil, errors.New("unavailable")
		}
		return support.Outputs.Pack(f.mode != "unsupported mode")
	}
	f.exact++
	if f.mode == "envelope reverted" {
		return nil, repeatedProbeError{}
	}
	return nil, nil
}

func (f *preparedRouteFixture) BatchRead(ctx context.Context, requests []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	results, err := f.preparedReader.BatchRead(ctx, requests)
	for i, request := range requests {
		if bytes.HasPrefix(request.Call.Data, accessmanager.NewAccessManager().GetABI().Methods["canCall"].ID) {
			results[i].Data, results[i].Err = f.CallContract(ctx, request.Call, request.Block)
		}
	}
	return results, err
}

func (f *preparedRouteFixture) CallContractWithCode(_ context.Context, call ethereum.CallMsg, block *big.Int, code []byte) ([]byte, error) {
	if block.Uint64() != 11 || !bytes.Equal(code, batchRuntime) {
		f.t.Fatal("incorrect probe identity or block")
	}
	f.probes++
	if f.mode == "probe reverted" {
		return nil, repeatedProbeError{}
	}
	output := executorABI.GetABI().Methods["execute"].Outputs
	values := make([][]byte, f.count)
	for i := range values {
		if f.mode == "invalid inner result" {
			values[i] = []byte{1}
			continue
		}
		values[i] = pack(f.t, output, []*big.Int{big.NewInt(int64(i))})
	}
	return batchArguments.Pack(values)
}

func TestPreparedSimulationUsesAuthorizedEnvelopeForEachRoute(t *testing.T) {
	for _, tc := range []struct {
		name           string
		count          int
		batch, forward bool
		mode           string
		wantErr        bool
	}{
		{"single executor multicall", 1, true, false, "", false},
		{"single executor multicall revert", 1, true, false, "probe reverted", true},
		{"forwarded execution", 1, false, true, "", false},
		{"forwarded multicall", 1, true, true, "", false},
		{"forwarded authorization denied", 1, false, true, "delayed grant", true},
		{"forwarded multiple executors", 2, false, true, "", false},
		{"forwarded multicall and executor", 2, true, true, "", false},
		{"forwarded multiple denied", 2, false, true, "delayed grant", true},
		{"forwarded multiple envelope revert", 2, false, true, "envelope reverted", true},
		{"delegated batched first member", 2, true, false, "", false},
		{"delegated invalid result", 2, false, false, "invalid inner result", true},
		{"delegated lost probe", 2, false, false, "probe reverted", true},
		{"delegated envelope revert", 2, false, false, "envelope reverted", true},
		{"delegated code error", 2, false, false, "code unavailable", true},
		{"delegation missing", 2, false, false, "no delegation", true},
		{"zero implementation", 2, false, false, "empty implementation", true},
		{"mode call error", 2, false, false, "mode unavailable", true},
		{"unsupported mode", 2, false, false, "unsupported mode", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, prepared, calls, leaves, cache := externalFixture(t, tc.count)
			f := &preparedRouteFixture{preparedReader: base, t: t, mode: tc.mode, count: tc.count}
			if tc.batch {
				var err error
				calls[0].Data, err = Multicall([][]byte{calls[0].Data, calls[0].Data})
				if err != nil {
					t.Fatal(err)
				}
				f.count++
			}
			var sender common.Address
			if tc.forward {
				sender = common.Address{88}
			}
			err := ValidatePreparedBatchForSender(t.Context(), f, prepared, calls, leaves, make([]map[uint]string, tc.count), base.members[0].caller, sender)
			if (err != nil) != tc.wantErr {
				t.Fatal("unexpected admission result", err)
			}
			published := cache.load(evidenceKey{"1", calls[0].Executor}) != nil
			if published == tc.wantErr {
				t.Fatal("incorrect evidence cache state", published)
			}
			if !tc.wantErr && (f.exact != 1 || f.probes != 1) {
				t.Fatal("missing exact envelope or ordered results", f.exact, f.probes)
			}
		})
	}
}

type preparedReadFault struct {
	*preparedReader
	failAt, calls int
	headerErr     bool
}

func (r *preparedReadFault) HeaderByNumber(ctx context.Context, b *big.Int) (*types.Header, error) {
	if r.headerErr {
		return nil, errors.New("header unavailable")
	}
	return r.preparedReader.HeaderByNumber(ctx, b)
}
func (r *preparedReadFault) BatchRead(ctx context.Context, queries []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	r.calls++
	if r.calls == r.failAt {
		return nil, errors.New("read group unavailable")
	}
	return r.preparedReader.BatchRead(ctx, queries)
}

func TestPreparedDiscoveryDoesNotPublishPartialEvidence(t *testing.T) {
	for _, failure := range []string{"header", "metadata", "events", "cancel after events"} {
		t.Run(failure, func(t *testing.T) {
			base, executors, accounts := preparedFixture(t, 2)
			r := &preparedReadFault{preparedReader: base, headerErr: failure == "header"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch failure {
			case "metadata":
				r.failAt = 1
			case "events":
				r.failAt = 2
			case "cancel after events":
				base.afterBatch = func(group int) {
					if group == 2 {
						cancel()
					}
				}
			}
			got, err := DiscoverCandidates(ctx, r, executors, accounts, base.members[0].caller, PreparationOptions{})
			if err == nil || len(got) != 0 {
				t.Fatal("returned partial discovery", got, err)
			}
		})
	}
}

func TestPreparedAdmissionRejectsIncompleteSimulationBackends(t *testing.T) {
	for _, mode := range []string{"read error", "malformed head", "single multicall backend", "delegated backend", "empty route simulator"} {
		t.Run(mode, func(t *testing.T) {
			n := 1
			if mode == "delegated backend" {
				n = 2
			}
			base, prepared, calls, leaves, cache := externalFixture(t, n)
			r := &preparedReadFault{preparedReader: base}
			if mode == "read error" {
				r.failAt = 1
			}
			if mode == "malformed head" {
				base.members[0].headers[11] = nil
			}
			if mode == "single multicall backend" {
				calls[0].Data, _ = Multicall([][]byte{calls[0].Data})
			}
			var err error
			if mode == "empty route simulator" {
				err = ValidatePreparedRoutesWithSimulation(t.Context(), r, prepared, calls, leaves, base.members[0].caller, nil)
			} else {
				err = ValidatePreparedBatch(t.Context(), r, prepared, calls, leaves, make([]map[uint]string, n), base.members[0].caller)
			}
			if err == nil || cache.load(evidenceKey{"1", calls[0].Executor}) != nil {
				t.Fatal("failed admission cached evidence", err)
			}
		})
	}
}

// Metadata and permissions succeed, but the node returned a truncated result for
// the actual execute. Admission must reject the member before caching its recipe.
type truncatedExecutionReader struct{ *preparedReader }

func (r truncatedExecutionReader) BatchRead(ctx context.Context, requests []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	results, err := r.preparedReader.BatchRead(ctx, requests)
	for i, q := range requests {
		if q.Kind == protocolio.ReadCall && isExecutionCall(q.Call.Data) {
			results[i].Data = []byte{1}
		}
	}
	return results, err
}
func TestTruncatedExecutionResultRejectsPreparedMember(t *testing.T) {
	r, p, c, l, cache := externalFixture(t, 1)
	err := ValidatePreparedBatch(t.Context(), truncatedExecutionReader{r}, p, c, l, []map[uint]string{nil}, r.members[0].caller)
	var member *MemberError
	if !errors.As(err, &member) || member.Index != 0 || cache.load(evidenceKey{"1", c[0].Executor}) != nil {
		t.Fatal("incomplete results admitted", err)
	}
}
