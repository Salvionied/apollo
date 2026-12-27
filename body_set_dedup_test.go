package apollo

import (
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

// TestRepeatedBodySetMembersEncodeOnce covers the body sets that the fluent
// API can be asked to fill twice with the same member. The ledger rejects a
// set with repeated members, and gouroboros refuses to encode one, so each
// repeat must collapse to a single member in both eras.
func TestRepeatedBodySetMembersEncodeOnce(t *testing.T) {
	const refTxHash = "0900000000000000000000000000000000000000000000000000000000000000"
	signer := guardKeyCredential(0x33).Credential
	for _, era := range []TargetEra{EraConway, EraDijkstra} {
		a, cc := guardTestBuilder(t, nil)
		addTestUtxo(cc.FixedChainContext, testAddress(t), 5_000_000, 0x09, 0)
		a = a.SetTargetEra(era).
			AddRequiredSigner(signer).
			AddRequiredSigner(signer)
		for range 2 {
			var err error
			if a, err = a.AddReferenceInput(refTxHash, 0); err != nil {
				t.Fatal(err)
			}
		}
		a, err := a.Complete()
		if err != nil {
			t.Fatalf("era %d: Complete: %v", era, err)
		}
		var refInputs, signers int
		if era == EraDijkstra {
			tx := decodeCompletedDijkstraTx(t, a)
			refInputs = len(tx.Body.TxReferenceInputs.Items())
			signers = len(tx.Body.TxGuards.KeyHashes)
		} else {
			txCbor, err := a.GetTxCbor()
			if err != nil {
				t.Fatal(err)
			}
			tx, err := conway.NewConwayTransactionFromCbor(txCbor)
			if err != nil {
				t.Fatalf("decode Conway transaction: %v", err)
			}
			refInputs = len(tx.Body.TxReferenceInputs.Items())
			signers = len(tx.Body.TxRequiredSigners.Items())
		}
		if refInputs != 1 || signers != 1 {
			t.Fatalf("era %d: reference inputs = %d, required signers = %d; want 1 each", era, refInputs, signers)
		}
	}
}
