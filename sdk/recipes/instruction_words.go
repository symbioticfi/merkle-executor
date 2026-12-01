package recipes

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
)

// wordIndex compares a full uint256 with a host bound before narrowing it.
func wordIndex(word []byte, limit int) (int, bool) {
	if len(word) < abiWord || limit < 0 || [24]byte(word) != [24]byte{} {
		return 0, false
	}
	n := binary.BigEndian.Uint64(word[24:32])
	return int(n), n <= uint64(limit)
}

// An ABI dynamic field points to a length followed by its elements. Keep the
// complete tail for nested arrays, whose offsets are relative to their first
// element's head. Valid offsets need not be canonical or word-aligned.
func dynamicElements(data []byte, head, width int) (tail []byte, count int, err error) {
	if head > len(data)-abiWord {
		return nil, 0, errors.New("missing dynamic ABI head")
	}
	offset, ok := wordIndex(data[head:], len(data)-abiWord)
	if !ok {
		return nil, 0, errors.New("dynamic ABI offset outside instruction")
	}
	tail = data[offset+abiWord:]
	count, ok = wordIndex(data[offset:], len(tail)/width)
	if !ok {
		return nil, 0, errors.New("dynamic ABI length outside instruction")
	}
	return tail, count, nil
}

func valueFromWord(word []byte) Value {
	n := new(big.Int)
	// Indices and small literals occupy at most one uint64. Decode their short
	// form directly without reserving limbs for all 27 bytes of a uint216.
	if [19]byte(word[5:24]) == [19]byte{} {
		n.SetUint64(binary.BigEndian.Uint64(word[24:32]))
	} else {
		n.SetBytes(word[5:32])
	}
	return Value{Source: word[4], Value: n}
}

func bindingVector(data []byte, field int) ([]Binding, error) {
	tail, count, err := dynamicElements(data, field, abiWord)
	if err != nil {
		return nil, err
	}
	bindings := make([]Binding, count)
	for i := range bindings {
		word := tail[i*abiWord:]
		bindings[i] = Binding{Offset: binary.BigEndian.Uint32(word), Value: valueFromWord(word)}
	}
	return bindings, nil
}

func decodeManageSlot(data []byte, slot *RuntimeSlot) error {
	leaves, count, err := dynamicElements(data, abiWord, abiWord)
	if err != nil {
		return err
	}
	arrays, rows, err := dynamicElements(data, 2*abiWord, abiWord)
	if err != nil {
		return err
	}
	if count != rows {
		return errors.New("managed leaf/binding counts differ")
	}
	slot.Gate = valueFromWord(data)
	slot.Leaves = make([]common.Hash, count)
	if count != 0 {
		slot.Bindings = make([][]Binding, count)
	}
	for i := range slot.Leaves {
		slot.Leaves[i] = common.Hash(leaves[i*abiWord:])
		slot.Bindings[i], err = bindingVector(arrays, i*abiWord)
		if err != nil {
			return err
		}
	}
	return nil
}

func inspectCallBindings(data []byte, headWords int, validate func(Value) error) error {
	// Both Call and Query begin with (address,bytes,uint256[]). Query has an
	// additional uint256 return index that must also fit in the static head.
	if len(data) < headWords*abiWord {
		return errors.New("incomplete call or query instruction")
	}
	_, length, err := dynamicElements(data, abiWord, 1)
	if err != nil {
		return err
	}
	bindings, err := bindingVector(data, 2*abiWord)
	if err != nil {
		return err
	}
	return validateBindings(bindings, length, validate)
}
