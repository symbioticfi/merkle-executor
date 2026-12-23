package transaction

import (
	"context"
	"math/big"
	"slices"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
)

type feeHistoryBackend struct {
	*practicalChain
	history *ethereum.FeeHistory
}

func (b feeHistoryBackend) FeeHistory(ctx context.Context, count uint64, newest *big.Int, percentiles []float64) (*ethereum.FeeHistory, error) {
	if count == 20 && newest.Uint64() == 0 && slices.Equal(percentiles, []float64{10}) {
		return b.history, nil
	}
	return b.practicalChain.FeeHistory(ctx, count, newest, percentiles)
}

func TestPriceWithFeeHistoryPolicy(t *testing.T) {
	policy := FeeHistoryPolicy{BlockCount: 20, RewardPercentile: 10, MaxPriorityFeeWei: 100_000_000}
	for _, tc := range []struct {
		name    string
		rewards []int64
		wantTip int64
		wantCap int64
		minimum uint64
	}{
		{
			name:    "lower median of historical Iris signing window",
			rewards: []int64{1000000, 0, 4150, 1000000, 3113, 0, 3113, 6226, 4150, 0, 373560, 0, 0, 0, 6226, 0, 3113, 3113, 0, 4150},
			wantTip: 3113,
			wantCap: 406_941_979,
		},
		{name: "zero median uses one wei", rewards: []int64{5, 0}, wantTip: 1, wantCap: 406_938_867},
		{name: "low median is raised to the minimum", rewards: []int64{5, 0}, wantTip: 1_000_000, wantCap: 407_938_866, minimum: 1_000_000},
		{name: "minimum above maximum is invalid", rewards: []int64{5}, minimum: 100_000_001},
		{name: "high median is capped", rewards: []int64{1e9}, wantTip: 100_000_000, wantCap: 506_938_866},
		{name: "negative reward is invalid", rewards: []int64{-1}},
		{name: "no rewards is invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &ethereum.FeeHistory{BaseFee: make([]*big.Int, len(tc.rewards)+1)}
			history.BaseFee[len(tc.rewards)] = big.NewInt(203_469_433)
			for _, reward := range tc.rewards {
				history.Reward = append(history.Reward, []*big.Int{big.NewInt(reward)})
			}
			policy := policy
			policy.MinPriorityFeeWei = tc.minimum
			m := Manager{backend: feeHistoryBackend{newPracticalChain(), history}, feeLimit: big.NewInt(100e9)}
			got, _, err := m.price(t.Context(), Request{FeeHistoryPolicy: policy}, fees{})
			if tc.wantTip == 0 {
				if err == nil {
					t.Fatal("invalid fee history was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.tip.Int64() != tc.wantTip || got.cap.Int64() != tc.wantCap {
				t.Fatalf("tip=%s cap=%s, want %d and %d", got.tip, got.cap, tc.wantTip, tc.wantCap)
			}
		})
	}
}
