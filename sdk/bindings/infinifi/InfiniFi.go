// Code generated via abigen V2 - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.

package infinifi

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Reference imports to suppress errors if they are not otherwise used.
var (
	_ = bytes.Equal
	_ = errors.New
	_ = big.NewInt
	_ = common.Big1
	_ = types.BloomLookup
	_ = abi.ConvertType
)

// InfiniFiMetaData contains all meta data concerning the InfiniFi contract.
var InfiniFiMetaData = bind.MetaData{
	ABI: "[{\"type\":\"function\",\"name\":\"getAddress\",\"stateMutability\":\"view\",\"inputs\":[{\"name\":\"_name\",\"type\":\"string\"}],\"outputs\":[{\"name\":\"\",\"type\":\"address\"}]},{\"type\":\"function\",\"name\":\"startUnwinding\",\"stateMutability\":\"nonpayable\",\"inputs\":[{\"name\":\"_shares\",\"type\":\"uint256\"},{\"name\":\"_unwindingEpochs\",\"type\":\"uint32\"}],\"outputs\":[]},{\"type\":\"function\",\"name\":\"withdraw\",\"stateMutability\":\"nonpayable\",\"inputs\":[{\"name\":\"_unwindingTimestamp\",\"type\":\"uint256\"}],\"outputs\":[]},{\"type\":\"function\",\"name\":\"redeem\",\"stateMutability\":\"nonpayable\",\"inputs\":[{\"name\":\"_to\",\"type\":\"address\"},{\"name\":\"_amount\",\"type\":\"uint256\"},{\"name\":\"_minAssetsOut\",\"type\":\"uint256\"}],\"outputs\":[{\"name\":\"\",\"type\":\"uint256\"}]},{\"type\":\"function\",\"name\":\"claimRedemption\",\"stateMutability\":\"nonpayable\",\"inputs\":[],\"outputs\":[]},{\"type\":\"function\",\"name\":\"positions\",\"stateMutability\":\"view\",\"inputs\":[{\"name\":\"id\",\"type\":\"bytes32\"}],\"outputs\":[{\"name\":\"shares\",\"type\":\"uint256\"},{\"name\":\"fromEpoch\",\"type\":\"uint32\"},{\"name\":\"toEpoch\",\"type\":\"uint32\"},{\"name\":\"fromRewardWeight\",\"type\":\"uint256\"},{\"name\":\"rewardWeightDecrease\",\"type\":\"uint256\"}]},{\"type\":\"function\",\"name\":\"balanceOf\",\"stateMutability\":\"view\",\"inputs\":[{\"name\":\"_user\",\"type\":\"address\"},{\"name\":\"_startUnwindingTimestamp\",\"type\":\"uint256\"}],\"outputs\":[{\"name\":\"\",\"type\":\"uint256\"}]},{\"type\":\"function\",\"name\":\"userPendingClaims\",\"stateMutability\":\"view\",\"inputs\":[{\"name\":\"recipient\",\"type\":\"address\"}],\"outputs\":[{\"name\":\"assetAmount\",\"type\":\"uint256\"}]}]",
	ID:  "InfiniFi",
}

// InfiniFi is an auto generated Go binding around an Ethereum contract.
type InfiniFi struct {
	abi abi.ABI
}

// GetABI returns the ABI associated with this contract binding.
func (c *InfiniFi) GetABI() abi.ABI {
	return c.abi
}

// NewInfiniFi creates a new instance of InfiniFi.
func NewInfiniFi() *InfiniFi {
	parsed, err := InfiniFiMetaData.ParseABI()
	if err != nil {
		panic(errors.New("invalid ABI: " + err.Error()))
	}
	return &InfiniFi{abi: *parsed}
}

// Instance creates a wrapper for a deployed contract instance at the given address.
// Use this to create the instance object passed to abigen v2 library functions Call, Transact, etc.
func (c *InfiniFi) Instance(backend bind.ContractBackend, addr common.Address) *bind.BoundContract {
	return bind.NewBoundContract(addr, c.abi, backend, backend, backend)
}

// PackBalanceOf is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x00fdd58e.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function balanceOf(address _user, uint256 _startUnwindingTimestamp) view returns(uint256)
func (infiniFi *InfiniFi) PackBalanceOf(user common.Address, startUnwindingTimestamp *big.Int) []byte {
	enc, err := infiniFi.abi.Pack("balanceOf", user, startUnwindingTimestamp)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackBalanceOf is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x00fdd58e.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function balanceOf(address _user, uint256 _startUnwindingTimestamp) view returns(uint256)
func (infiniFi *InfiniFi) TryPackBalanceOf(user common.Address, startUnwindingTimestamp *big.Int) ([]byte, error) {
	return infiniFi.abi.Pack("balanceOf", user, startUnwindingTimestamp)
}

// UnpackBalanceOf is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x00fdd58e.
//
// Solidity: function balanceOf(address _user, uint256 _startUnwindingTimestamp) view returns(uint256)
func (infiniFi *InfiniFi) UnpackBalanceOf(data []byte) (*big.Int, error) {
	out, err := infiniFi.abi.Unpack("balanceOf", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackClaimRedemption is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xa16ba4e0.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function claimRedemption() returns()
func (infiniFi *InfiniFi) PackClaimRedemption() []byte {
	enc, err := infiniFi.abi.Pack("claimRedemption")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackClaimRedemption is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xa16ba4e0.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function claimRedemption() returns()
func (infiniFi *InfiniFi) TryPackClaimRedemption() ([]byte, error) {
	return infiniFi.abi.Pack("claimRedemption")
}

// PackGetAddress is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xbf40fac1.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getAddress(string _name) view returns(address)
func (infiniFi *InfiniFi) PackGetAddress(name string) []byte {
	enc, err := infiniFi.abi.Pack("getAddress", name)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetAddress is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xbf40fac1.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getAddress(string _name) view returns(address)
func (infiniFi *InfiniFi) TryPackGetAddress(name string) ([]byte, error) {
	return infiniFi.abi.Pack("getAddress", name)
}

// UnpackGetAddress is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xbf40fac1.
//
// Solidity: function getAddress(string _name) view returns(address)
func (infiniFi *InfiniFi) UnpackGetAddress(data []byte) (common.Address, error) {
	out, err := infiniFi.abi.Unpack("getAddress", data)
	if err != nil {
		return *new(common.Address), err
	}
	out0 := *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	return out0, nil
}

// PackPositions is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x514ea4bf.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function positions(bytes32 id) view returns(uint256 shares, uint32 fromEpoch, uint32 toEpoch, uint256 fromRewardWeight, uint256 rewardWeightDecrease)
func (infiniFi *InfiniFi) PackPositions(id [32]byte) []byte {
	enc, err := infiniFi.abi.Pack("positions", id)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackPositions is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x514ea4bf.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function positions(bytes32 id) view returns(uint256 shares, uint32 fromEpoch, uint32 toEpoch, uint256 fromRewardWeight, uint256 rewardWeightDecrease)
func (infiniFi *InfiniFi) TryPackPositions(id [32]byte) ([]byte, error) {
	return infiniFi.abi.Pack("positions", id)
}

// PositionsOutput serves as a container for the return parameters of contract
// method Positions.
type PositionsOutput struct {
	Shares               *big.Int
	FromEpoch            uint32
	ToEpoch              uint32
	FromRewardWeight     *big.Int
	RewardWeightDecrease *big.Int
}

// UnpackPositions is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x514ea4bf.
//
// Solidity: function positions(bytes32 id) view returns(uint256 shares, uint32 fromEpoch, uint32 toEpoch, uint256 fromRewardWeight, uint256 rewardWeightDecrease)
func (infiniFi *InfiniFi) UnpackPositions(data []byte) (PositionsOutput, error) {
	out, err := infiniFi.abi.Unpack("positions", data)
	outstruct := new(PositionsOutput)
	if err != nil {
		return *outstruct, err
	}
	outstruct.Shares = abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	outstruct.FromEpoch = *abi.ConvertType(out[1], new(uint32)).(*uint32)
	outstruct.ToEpoch = *abi.ConvertType(out[2], new(uint32)).(*uint32)
	outstruct.FromRewardWeight = abi.ConvertType(out[3], new(big.Int)).(*big.Int)
	outstruct.RewardWeightDecrease = abi.ConvertType(out[4], new(big.Int)).(*big.Int)
	return *outstruct, nil
}

// PackRedeem is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x2b83cccd.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function redeem(address _to, uint256 _amount, uint256 _minAssetsOut) returns(uint256)
func (infiniFi *InfiniFi) PackRedeem(to common.Address, amount *big.Int, minAssetsOut *big.Int) []byte {
	enc, err := infiniFi.abi.Pack("redeem", to, amount, minAssetsOut)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackRedeem is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x2b83cccd.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function redeem(address _to, uint256 _amount, uint256 _minAssetsOut) returns(uint256)
func (infiniFi *InfiniFi) TryPackRedeem(to common.Address, amount *big.Int, minAssetsOut *big.Int) ([]byte, error) {
	return infiniFi.abi.Pack("redeem", to, amount, minAssetsOut)
}

// UnpackRedeem is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x2b83cccd.
//
// Solidity: function redeem(address _to, uint256 _amount, uint256 _minAssetsOut) returns(uint256)
func (infiniFi *InfiniFi) UnpackRedeem(data []byte) (*big.Int, error) {
	out, err := infiniFi.abi.Unpack("redeem", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackStartUnwinding is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xc00716ea.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function startUnwinding(uint256 _shares, uint32 _unwindingEpochs) returns()
func (infiniFi *InfiniFi) PackStartUnwinding(shares *big.Int, unwindingEpochs uint32) []byte {
	enc, err := infiniFi.abi.Pack("startUnwinding", shares, unwindingEpochs)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackStartUnwinding is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xc00716ea.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function startUnwinding(uint256 _shares, uint32 _unwindingEpochs) returns()
func (infiniFi *InfiniFi) TryPackStartUnwinding(shares *big.Int, unwindingEpochs uint32) ([]byte, error) {
	return infiniFi.abi.Pack("startUnwinding", shares, unwindingEpochs)
}

// PackUserPendingClaims is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x80dcff13.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function userPendingClaims(address recipient) view returns(uint256 assetAmount)
func (infiniFi *InfiniFi) PackUserPendingClaims(recipient common.Address) []byte {
	enc, err := infiniFi.abi.Pack("userPendingClaims", recipient)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackUserPendingClaims is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x80dcff13.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function userPendingClaims(address recipient) view returns(uint256 assetAmount)
func (infiniFi *InfiniFi) TryPackUserPendingClaims(recipient common.Address) ([]byte, error) {
	return infiniFi.abi.Pack("userPendingClaims", recipient)
}

// UnpackUserPendingClaims is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x80dcff13.
//
// Solidity: function userPendingClaims(address recipient) view returns(uint256 assetAmount)
func (infiniFi *InfiniFi) UnpackUserPendingClaims(data []byte) (*big.Int, error) {
	out, err := infiniFi.abi.Unpack("userPendingClaims", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackWithdraw is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x2e1a7d4d.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function withdraw(uint256 _unwindingTimestamp) returns()
func (infiniFi *InfiniFi) PackWithdraw(unwindingTimestamp *big.Int) []byte {
	enc, err := infiniFi.abi.Pack("withdraw", unwindingTimestamp)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackWithdraw is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x2e1a7d4d.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function withdraw(uint256 _unwindingTimestamp) returns()
func (infiniFi *InfiniFi) TryPackWithdraw(unwindingTimestamp *big.Int) ([]byte, error) {
	return infiniFi.abi.Pack("withdraw", unwindingTimestamp)
}
