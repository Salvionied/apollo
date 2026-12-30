package apollo

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/dijkstra"

	"github.com/Salvionied/apollo/v2/backend"
)

// The cardano-ledger Dijkstra golden files (see
// testdata/cardano-ledger/README.md) pin Apollo's Dijkstra handling to the
// ledger's own reference encoding and parameters.
const dijkstraGoldenDir = "testdata/cardano-ledger"

func readDijkstraGolden(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dijkstraGoldenDir, "dijkstra-"+name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// dijkstraGoldenTxParts splits the golden mempool transaction into its
// top-level components without going through any gouroboros type.
func dijkstraGoldenTxParts(t *testing.T) []cbor.RawMessage {
	t.Helper()
	var parts []cbor.RawMessage
	if _, err := cbor.Decode(readDijkstraGolden(t, "tx.cbor"), &parts); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 {
		t.Fatalf("golden transaction has %d components, want the 3-component mempool form", len(parts))
	}
	return parts
}

func loadDijkstraGolden(t *testing.T) *Apollo {
	t.Helper()
	a, err := (&Apollo{}).LoadTxCbor(hex.EncodeToString(readDijkstraGolden(t, "tx.cbor")))
	if err != nil {
		t.Fatalf("LoadTxCbor: %v", err)
	}
	return a
}

// TestDijkstraLedgerGoldenRoundTrip checks that Apollo decodes the ledger's
// example transaction and preserves its bytes. Decoded gouroboros types return
// their input bytes when marshaled, so this does not exercise the encoders;
// TestDijkstraLedgerGoldenFieldEncodings does.
func TestDijkstraLedgerGoldenRoundTrip(t *testing.T) {
	golden := readDijkstraGolden(t, "tx.cbor")
	a := loadDijkstraGolden(t)
	if a.targetEra != EraDijkstra || a.GetDijkstraTx() == nil || a.GetTx() != nil {
		t.Fatal("the ledger's example transaction must load as Dijkstra")
	}
	got, err := a.GetTxCbor()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, golden) {
		t.Fatal("GetTxCbor does not preserve the ledger's bytes")
	}

	// The example must keep carrying the Dijkstra-only body fields and witnesses
	// that these tests decode and re-encode.
	tx := a.GetDijkstraTx()
	body := tx.Body
	for name, present := range map[string]bool{
		"guards (14)":                     body.TxGuards != nil,
		"direct deposits (25)":            len(body.TxDirectDeposits) > 0,
		"account balance intervals (26)":  len(body.TxBalanceIntervals) > 0,
		"current treasury value (21)":     body.TxCurrentTreasuryValue > 0,
		"Plutus V4 scripts (witness key)": len(tx.WitnessSet.WsPlutusV4Scripts.Items()) > 0,
	} {
		if !present {
			t.Errorf("golden transaction lacks %s; the fixture no longer covers it", name)
		}
	}
}

// TestDijkstraLedgerGoldenFieldEncodings rebuilds the Dijkstra-only body fields
// and witnesses of the example transaction from their decoded values, without
// the input bytes that decoded types keep, and compares their encodings with
// the ledger's. Maps are compared entry by entry, because gouroboros orders map
// keys differently from the ledger's example.
func TestDijkstraLedgerGoldenFieldEncodings(t *testing.T) {
	parts := dijkstraGoldenTxParts(t)
	tx := loadDijkstraGolden(t).GetDijkstraTx()
	if tx.Body.TxGuards == nil {
		t.Fatal("golden transaction lacks guards")
	}

	rawFields := func(data []byte) map[uint64]cbor.RawMessage {
		t.Helper()
		var fields map[uint64]cbor.RawMessage
		if _, err := cbor.Decode(data, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	encodeFields := func(v any) map[uint64]cbor.RawMessage {
		t.Helper()
		data, err := cbor.Encode(v)
		if err != nil {
			t.Fatal(err)
		}
		return rawFields(data)
	}
	goldenBody, goldenWitnesses := rawFields(parts[0]), rawFields(parts[1])
	body := encodeFields(&dijkstra.DijkstraTransactionBody{
		TxGuards: &dijkstra.DijkstraGuards{
			Credentials: tx.Body.TxGuards.Credentials,
			KeyHashes:   tx.Body.TxGuards.KeyHashes,
		},
		TxCurrentTreasuryValue: tx.Body.TxCurrentTreasuryValue,
		TxDirectDeposits:       tx.Body.TxDirectDeposits,
		TxBalanceIntervals:     tx.Body.TxBalanceIntervals,
	})
	witnesses := encodeFields(&dijkstra.DijkstraTransactionWitnessSet{
		WsPlutusV4Scripts: cbor.NewSetType(tx.WitnessSet.WsPlutusV4Scripts.Items(), true),
	})

	for _, c := range []struct {
		name      string
		got, want cbor.RawMessage
		isMap     bool
	}{
		{"guards (14)", body[14], goldenBody[14], false},
		{"current treasury value (21)", body[21], goldenBody[21], false},
		{"direct deposits (25)", body[25], goldenBody[25], true},
		{"account balance intervals (26)", body[26], goldenBody[26], true},
		{"Plutus V4 scripts (witness key 8)", witnesses[8], goldenWitnesses[8], false},
	} {
		if len(c.want) == 0 {
			t.Errorf("golden transaction lacks %s", c.name)
			continue
		}
		equal := bytes.Equal(c.got, c.want)
		if c.isMap {
			var got, want map[cbor.ByteString]cbor.RawMessage
			if _, err := cbor.Decode(c.got, &got); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if _, err := cbor.Decode(c.want, &want); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			equal = len(c.got) == len(c.want) && maps.EqualFunc(got, want,
				func(x, y cbor.RawMessage) bool { return bytes.Equal(x, y) })
		}
		if !equal {
			t.Errorf("%s encodes as %x, want %x", c.name, c.got, c.want)
		}
	}
}

// TestDijkstraLedgerGoldenHashes checks the two hashes the ledger defines over
// the example transaction. The transaction ID is the hash of the body bytes.
// hashtx.hex is the ledger's hashAnnotated of the whole transaction, which
// hashes its block-body form [body, witnesses, auxiliary data, is_valid];
// matching it shows that the bytes Apollo emits are exactly the ledger's
// transaction, differing only by the envelope that CIP-167 assigns to the
// mempool.
func TestDijkstraLedgerGoldenHashes(t *testing.T) {
	parts := dijkstraGoldenTxParts(t)
	tx := loadDijkstraGolden(t).GetDijkstraTx()

	wantID := common.Blake2b256Hash(parts[0])
	if id := tx.Hash(); id != wantID {
		t.Fatalf("transaction ID = %s, want blake2b-256 of the body bytes %s", id, wantID)
	}

	txCbor, err := loadDijkstraGolden(t).GetTxCbor()
	if err != nil {
		t.Fatal(err)
	}
	if txCbor[0] != 0x83 {
		t.Fatalf("Apollo emitted header %#x, want a definite 3-element array", txCbor[0])
	}
	blockForm := append([]byte{0x84}, txCbor[1:]...)
	blockForm = append(blockForm, 0xf5) // is_valid = true
	want := strings.TrimSpace(string(readDijkstraGolden(t, "hashtx.hex")))
	if got := common.Blake2b256Hash(blockForm); got.String() != want {
		t.Fatalf("block-form hash = %s, want hashtx.hex %s", got, want)
	}
}

func TestDijkstraLedgerGoldenSigningPreservesTransaction(t *testing.T) {
	parts := dijkstraGoldenTxParts(t)
	a := loadDijkstraGolden(t)
	before := len(a.GetDijkstraTx().WitnessSet.VkeyWitnesses.Items())
	a.SetMaxFee(int64(a.GetDijkstraTx().Body.TxFee)) //nolint:gosec // golden fee is small
	seed := bytes.Repeat([]byte{0x42}, ed25519.SeedSize)
	if _, err := a.SignWithSkey(seed); err != nil {
		t.Fatal(err)
	}
	txCbor, err := a.GetTxCbor()
	if err != nil {
		t.Fatal(err)
	}
	signed, err := dijkstra.NewDijkstraTransactionFromCbor(txCbor)
	if err != nil {
		t.Fatalf("decode signed golden transaction: %v", err)
	}
	if !bytes.Equal(signed.Body.Cbor(), parts[0]) {
		t.Fatal("signing changed the golden body bytes")
	}
	witnesses := signed.WitnessSet.VkeyWitnesses.Items()
	if len(witnesses) != before+1 {
		t.Fatalf("vkey witnesses = %d, want %d", len(witnesses), before+1)
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	id := signed.Hash()
	for _, w := range witnesses {
		if bytes.Equal(w.Vkey, pub) {
			if !ed25519.Verify(pub, id.Bytes(), w.Signature) {
				t.Fatal("the new signature does not verify against the transaction ID")
			}
			return
		}
	}
	t.Fatal("the signed transaction lacks the new vkey witness")
}

// dijkstraGoldenPParams holds the golden pparams.json fields that price a
// transaction, decoded without passing through floating point.
type dijkstraGoldenPParams struct {
	ExecutionUnitPrices struct {
		PriceMemory json.Number `json:"priceMemory"`
		PriceSteps  json.Number `json:"priceSteps"`
	} `json:"executionUnitPrices"`
	MinFeeRefScriptCostPerByte json.Number `json:"minFeeRefScriptCostPerByte"`
	RefScriptCostStride        int         `json:"refScriptCostStride"`
	RefScriptCostMultiplier    json.Number `json:"refScriptCostMultiplier"`
	MaxRefScriptSizePerTx      int         `json:"maxRefScriptSizePerTx"`
}

func readDijkstraGoldenPParams(t *testing.T) dijkstraGoldenPParams {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(readDijkstraGolden(t, "pparams.json")))
	dec.UseNumber()
	var pp dijkstraGoldenPParams
	if err := dec.Decode(&pp); err != nil {
		t.Fatal(err)
	}
	return pp
}

func goldenRat(t *testing.T, n json.Number) *big.Rat {
	t.Helper()
	r, ok := new(big.Rat).SetString(string(n))
	if !ok {
		t.Fatalf("golden number %q", n)
	}
	return r
}

func goldenFloat(t *testing.T, n json.Number) float64 {
	t.Helper()
	f, err := n.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// TestDijkstraLedgerGoldenExecutionUnitFee prices the golden transaction's
// redeemers at the golden prices and compares Apollo with the ledger's
// ceiling(priceMemory*mem + priceSteps*steps) over exact rationals. Prices
// reach Apollo as float64 from JSON providers, so the float fields alone must
// still yield the exact fee.
func TestDijkstraLedgerGoldenExecutionUnitFee(t *testing.T) {
	gp := readDijkstraGoldenPParams(t)
	priceMem := goldenRat(t, gp.ExecutionUnitPrices.PriceMemory)
	priceSteps := goldenRat(t, gp.ExecutionUnitPrices.PriceSteps)
	pp := backend.ProtocolParameters{
		PriceMem:  goldenFloat(t, gp.ExecutionUnitPrices.PriceMemory),
		PriceStep: goldenFloat(t, gp.ExecutionUnitPrices.PriceSteps),
	}
	ceil := func(mem, steps int64) int64 {
		total := new(big.Rat).Mul(priceMem, big.NewRat(mem, 1))
		total.Add(total, new(big.Rat).Mul(priceSteps, big.NewRat(steps, 1)))
		q, r := new(big.Int).QuoRem(total.Num(), total.Denom(), new(big.Int))
		if r.Sign() > 0 {
			q.Add(q, big.NewInt(1))
		}
		return q.Int64()
	}

	var mem, steps int64
	for _, v := range loadDijkstraGolden(t).GetDijkstraTx().WitnessSet.WsRedeemers.Redeemers {
		mem += int64(v.ExUnits.Memory)  //nolint:gosec // golden budgets are small
		steps += int64(v.ExUnits.Steps) //nolint:gosec // golden budgets are small
	}
	if mem == 0 || steps == 0 {
		t.Fatal("golden transaction must carry a script budget")
	}
	cases := [][2]int64{
		{mem, steps},
		// Budgets whose exact fee is a whole number, where float arithmetic
		// overshoots by a lovelace.
		{10_000, 1_750_000_000},
		{10_000, 7_000_000_000},
	}
	for _, c := range cases {
		got, err := executionUnitFee(pp, c[0], c[1])
		if err != nil {
			t.Fatal(err)
		}
		if want := ceil(c[0], c[1]); got != want {
			t.Errorf("execution unit fee for mem=%d steps=%d = %d, want %d", c[0], c[1], got, want)
		}
	}
}

// goldenTierRefScriptFee is the ledger's tierRefScriptFee: whole strides are
// priced at a price that grows by the multiplier per stride, the remainder at
// the current price, and the total is floored.
func goldenTierRefScriptFee(base, multiplier *big.Rat, stride, size int) int64 {
	acc := new(big.Rat)
	price := new(big.Rat).Set(base)
	for size >= stride {
		acc.Add(acc, new(big.Rat).Mul(price, big.NewRat(int64(stride), 1)))
		price.Mul(price, multiplier)
		size -= stride
	}
	acc.Add(acc, new(big.Rat).Mul(price, big.NewRat(int64(size), 1)))
	return new(big.Int).Quo(acc.Num(), acc.Denom()).Int64()
}

// TestDijkstraLedgerGoldenReferenceScriptFee prices reference scripts with the
// golden Dijkstra stride, multiplier and size limit, as a backend that reports
// them supplies them, and compares Apollo with the ledger formula at the tier
// boundaries and the limit.
func TestDijkstraLedgerGoldenReferenceScriptFee(t *testing.T) {
	gp := readDijkstraGoldenPParams(t)
	base := goldenRat(t, gp.MinFeeRefScriptCostPerByte)
	multiplier := goldenRat(t, gp.RefScriptCostMultiplier)
	stride, limit := gp.RefScriptCostStride, gp.MaxRefScriptSizePerTx
	if stride <= 0 || limit <= 0 || multiplier.Cmp(big.NewRat(1, 1)) <= 0 {
		t.Fatalf("golden reference-script parameters stride=%d limit=%d multiplier=%s", stride, limit, multiplier)
	}
	pp := backend.ProtocolParameters{
		MinFeeRefScriptCostPerByteRational:       base,
		MinFeeReferenceScriptsRange:              stride,
		MinFeeReferenceScriptsMultiplierRational: multiplier,
		MaximumReferenceScriptsSize:              limit,
	}
	a := &Apollo{targetEra: EraDijkstra}
	for _, size := range []int{1, stride - 1, stride, stride + 1, 3*stride + stride/3, limit} {
		got, err := a.eraReferenceScriptFee(size, pp)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if want := goldenTierRefScriptFee(base, multiplier, stride, size); got != want {
			t.Errorf("reference-script fee for %d bytes = %d, want %d", size, got, want)
		}
	}
	if _, err := a.eraReferenceScriptFee(limit+1, pp); err == nil {
		t.Errorf("%d bytes of reference scripts must exceed the golden limit of %d", limit+1, limit)
	}
}

// TestDijkstraLedgerGoldenMalformed checks that a damaged golden transaction is
// refused rather than loaded as something else.
func TestDijkstraLedgerGoldenMalformed(t *testing.T) {
	golden := readDijkstraGolden(t, "tx.cbor")
	cases := map[string][]byte{
		"truncated":       golden[:len(golden)-1],
		"trailing bytes":  append(bytes.Clone(golden), 0x00),
		"empty":           {},
		"body only":       append([]byte{0x81}, dijkstraGoldenTxParts(t)[0]...),
		"non-array start": append([]byte{0xa3}, golden[1:]...),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := (&Apollo{}).LoadTxCbor(hex.EncodeToString(data)); err == nil {
				t.Fatal("LoadTxCbor accepted a malformed transaction")
			}
		})
	}
}
