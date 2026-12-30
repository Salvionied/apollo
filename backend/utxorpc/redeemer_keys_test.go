package utxorpc

import (
	"testing"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// testTxCbor encodes a transaction with one input, no outputs and a single
// redeemer with the given tag at index 0. A Dijkstra transaction uses the
// three-component envelope without is_valid; a Conway one carries is_valid.
func testTxCbor(t *testing.T, dijkstra bool, tag common.RedeemerTag) []byte {
	t.Helper()
	body, err := cbor.Encode(map[uint]any{
		0: cbor.Tag{Number: 258, Content: []any{[]any{make([]byte, common.Blake2b256Size), uint64(0)}}},
		1: []any{},
		2: uint64(200_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	// {5: {[tag, 0]: [0, [1, 1]]}}: a map-encoded redeemer, which both eras
	// accept.
	witnesses := []byte{0xa1, 0x05, 0xa1, 0x82, byte(tag), 0x00, 0x82, 0x00, 0x82, 0x01, 0x01}
	envelope := []any{cbor.RawMessage(body), cbor.RawMessage(witnesses)}
	if !dijkstra {
		envelope = append(envelope, true)
	}
	envelope = append(envelope, nil)
	tx, err := cbor.Encode(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestExpectedRedeemerKeysDecodesEachEra(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dijkstra bool
		tag      common.RedeemerTag
	}{
		{"conway spend", false, common.RedeemerTagSpend},
		{"dijkstra spend", true, common.RedeemerTagSpend},
		{"dijkstra guarding", true, common.RedeemerTagGuarding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := expectedRedeemerKeys(testTxCbor(t, tc.dijkstra, tc.tag))
			if err != nil {
				t.Fatal(err)
			}
			want := common.RedeemerKey{Tag: tc.tag, Index: 0}
			if _, ok := got[want]; !ok || len(got) != 1 {
				t.Fatalf("expectedRedeemerKeys() = %v, want only %v", got, want)
			}
		})
	}
}

func TestExpectedRedeemerKeysRejectsMalformedTransaction(t *testing.T) {
	for _, txCbor := range [][]byte{nil, {0x80}, {0x84, 0xa0, 0xa0, 0xf5, 0xf6}} {
		if _, err := expectedRedeemerKeys(txCbor); err == nil {
			t.Errorf("expectedRedeemerKeys(%x) succeeded, want an error", txCbor)
		}
	}
}
