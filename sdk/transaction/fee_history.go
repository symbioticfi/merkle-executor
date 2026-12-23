package transaction

import (
	"context"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
)

func (m *Manager) feeHistory(ctx context.Context, head *types.Header, policy FeeHistoryPolicy) (tip, base *big.Int, err error) {
	blocks, percentile := uint64(1), 50.0
	if policy.BlockCount != 0 {
		blocks, percentile = policy.BlockCount, policy.RewardPercentile
		if !(0 <= percentile && percentile <= 100) || policy.MaxPriorityFeeWei == 0 || policy.MinPriorityFeeWei > policy.MaxPriorityFeeWei {
			return nil, nil, errors.New("invalid transaction fee history policy")
		}
	}
	history, err := m.backend.FeeHistory(ctx, blocks, head.Number, []float64{percentile})
	if err != nil {
		return nil, nil, protocolio.Failure("read transaction fee", err)
	}
	if history == nil || len(history.Reward) == 0 || uint64(len(history.Reward)) > blocks {
		return nil, nil, errors.New("invalid transaction fee history")
	}
	base = head.BaseFee
	if policy.BlockCount != 0 {
		if len(history.BaseFee) != len(history.Reward)+1 || !uint256(history.BaseFee[len(history.BaseFee)-1]) {
			return nil, nil, errors.New("invalid transaction fee history base fee")
		}
		base = history.BaseFee[len(history.BaseFee)-1]
	}
	rewards := make([]*big.Int, 0, len(history.Reward))
	for _, row := range history.Reward {
		if len(row) != 1 || !uint256(row[0]) {
			return nil, nil, errors.New("invalid transaction fee reward")
		}
		rewards = append(rewards, row[0])
	}
	slices.SortFunc(rewards, (*big.Int).Cmp)
	tip = new(big.Int).Set(rewards[(len(rewards)-1)/2])
	if tip.Sign() == 0 {
		tip.SetInt64(1)
	}
	if maxTip := new(big.Int).SetUint64(policy.MaxPriorityFeeWei); policy.BlockCount != 0 && tip.Cmp(maxTip) > 0 {
		tip = maxTip
	}
	if minTip := new(big.Int).SetUint64(policy.MinPriorityFeeWei); policy.BlockCount != 0 && tip.Cmp(minTip) < 0 {
		tip = minTip
	}
	return tip, base, nil
}
