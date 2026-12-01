package transaction

import (
	"context"
	"math/big"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type optimizedChain struct{ *practicalChain }

func (optimizedChain) OptimizedAccessList(context.Context, ethereum.CallMsg, *types.Header) types.AccessList {
	return types.AccessList{{Address: common.Address{1}, StorageKeys: []common.Hash{{2}}}}
}

func (optimizedChain) EstimateGas(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
	if len(msg.AccessList) != 0 {
		return 22_000, nil
	}
	return 25_000, nil
}

func TestQuoteUsesAccessListOnlyWhenRequested(t *testing.T) {
	backend := optimizedChain{newPracticalChain()}
	m := Manager{backend: backend, cfg: Config{MaxGas: 50_000}, signer: practicalSigning(t, "1"), feeLimit: big.NewInt(100e9)}
	for _, tc := range []struct {
		optimize bool
		gas      uint64
		entries  int
	}{{false, 27_500, 0}, {true, 24_200, 1}} {
		gas, _, _, list, err := m.quote(t.Context(), Request{To: common.Address{9}, OptimizeAccessList: tc.optimize}, fees{})
		if err != nil || gas != tc.gas || len(list) != tc.entries {
			t.Fatalf("optimize=%t: gas %d, entries %d, err %v", tc.optimize, gas, len(list), err)
		}
	}
}
