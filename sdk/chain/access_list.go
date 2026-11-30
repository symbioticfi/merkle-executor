package chain

import (
	"bytes"
	"context"
	"slices"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/errgroup"
)

type simulationCall struct {
	Status     hexutil.Uint64  `json:"status"`
	GasUsed    hexutil.Uint64  `json:"gasUsed"`
	ReturnData hexutil.Bytes   `json:"returnData"`
	Logs       []simulationLog `json:"logs"`
}

type simulationLog struct {
	Address common.Address `json:"address"`
	Topics  []common.Hash  `json:"topics"`
	Data    hexutil.Bytes  `json:"data"`
}

// OptimizedAccessList compares the plain and listed calls at the same parent.
// Unsupported RPC methods or a costly, divergent or failed replay use the plain transaction.
func (c *Client) OptimizedAccessList(ctx context.Context, msg ethereum.CallMsg, head *types.Header) types.AccessList {
	return OptimizeAccessList(ctx, c.Client.Client(), msg, head)
}

// OptimizeAccessList shares the SDK probe with hosts that own their read RPC.
func OptimizeAccessList(ctx context.Context, client *rpc.Client, msg ethereum.CallMsg, head *types.Header) types.AccessList {
	if client == nil || head == nil {
		return nil
	}
	at := rpc.BlockNumberOrHashWithHash(head.Hash(), true)
	base := accessListArg(msg)
	var generated struct {
		AccessList types.AccessList `json:"accessList"`
		Error      string           `json:"error"`
	}
	if err := client.CallContext(ctx, &generated, "eth_createAccessList", base, at); err != nil || generated.Error != "" || len(generated.AccessList) == 0 {
		return nil
	}

	listed := accessListArg(msg)
	listed["accessList"] = generated.AccessList
	var variants [2]simulationCall
	group, probe := errgroup.WithContext(ctx)
	for i, arg := range [2]map[string]any{base, listed} {
		group.Go(func() error {
			var blocks []struct {
				Calls []simulationCall `json:"calls"`
			}
			request := map[string]any{
				"blockStateCalls": []map[string]any{{"calls": []map[string]any{arg}}},
			}
			err := client.CallContext(probe, &blocks, "eth_simulateV1", request, at)
			if err == nil && len(blocks) == 1 && len(blocks[0].Calls) == 1 {
				variants[i] = blocks[0].Calls[0]
			}
			return err
		})
	}
	if group.Wait() != nil || !cheaperAccessList(variants[0], variants[1]) {
		return nil
	}
	return generated.AccessList
}

func cheaperAccessList(base, listed simulationCall) bool {
	return base.Status == 1 && listed.Status == 1 && listed.GasUsed > 0 && listed.GasUsed < base.GasUsed &&
		bytes.Equal(base.ReturnData, listed.ReturnData) &&
		slices.EqualFunc(base.Logs, listed.Logs, func(a, b simulationLog) bool {
			return a.Address == b.Address && slices.Equal(a.Topics, b.Topics) && bytes.Equal(a.Data, b.Data)
		})
}

func accessListArg(msg ethereum.CallMsg) map[string]any {
	args := map[string]any{"from": msg.From, "to": msg.To}
	if len(msg.Data) != 0 {
		args["input"] = hexutil.Bytes(msg.Data)
	}
	if msg.Gas != 0 {
		args["gas"] = hexutil.Uint64(msg.Gas)
	}
	if msg.Value != nil {
		args["value"] = (*hexutil.Big)(msg.Value)
	}
	if msg.GasPrice != nil {
		args["gasPrice"] = (*hexutil.Big)(msg.GasPrice)
	}
	if msg.GasFeeCap != nil {
		args["maxFeePerGas"] = (*hexutil.Big)(msg.GasFeeCap)
	}
	if msg.GasTipCap != nil {
		args["maxPriorityFeePerGas"] = (*hexutil.Big)(msg.GasTipCap)
	}
	if len(msg.AccessList) != 0 {
		args["accessList"] = msg.AccessList
	}
	return args
}
