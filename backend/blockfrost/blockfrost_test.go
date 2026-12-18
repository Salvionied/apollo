package blockfrost

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/mary"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"

	"github.com/Salvionied/apollo/v2/backend"
	"github.com/Salvionied/apollo/v2/internal/scriptutil"
)

type contextRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f contextRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

var _ backend.ContextChainContext = (*BlockFrostChainContext)(nil)

func TestRequestContextPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	chainContext := NewBlockFrostChainContext("https://example.invalid", 0, "")
	chainContext.client.Transport = contextRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return nil, req.Context().Err()
	})

	_, err := chainContext.TipContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TipContext() error = %v, want context.Canceled", err)
	}
}

func TestSubmitTxRejectsUnrelatedID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`"` + strings.Repeat("a", 64) + `"`))
	}))
	t.Cleanup(server.Close)

	txCbor := []byte{0x84, 0xa0, 0xa0, 0xf5, 0xf6}
	_, err := NewBlockFrostChainContext(server.URL, 0, "").SubmitTx(txCbor)
	if err == nil || !strings.Contains(err.Error(), "transaction ID") {
		t.Fatalf("SubmitTx() error = %v, want transaction ID mismatch", err)
	}
}

func TestRequestRejectsCrossOriginRedirect(t *testing.T) {
	var forwarded atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL+"/capture", http.StatusFound)
	}))
	defer source.Close()

	ctx := NewBlockFrostChainContext(source.URL, 0, "secret-project-id")
	if _, err := ctx.requestContext(context.Background(), http.MethodGet, "/blocks/latest", nil, ""); err == nil {
		t.Fatal("expected cross-origin redirect to fail")
	}
	if got := forwarded.Load(); got != 0 {
		t.Fatalf("cross-origin destination received %d requests", got)
	}
}

func TestRequestAllowsSameOriginRedirect(t *testing.T) {
	var gotCredential string
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		gotCredential = r.Header.Get("project_id")
		_, _ = w.Write([]byte("ok"))
	}))
	defer source.Close()

	ctx := NewBlockFrostChainContext(source.URL, 0, "secret-project-id")
	if _, err := ctx.requestContext(context.Background(), http.MethodGet, "/start", nil, ""); err != nil {
		t.Fatal(err)
	}
	if gotCredential != "secret-project-id" {
		t.Fatalf("redirected request credential = %q", gotCredential)
	}
}

// TestBaseUrlUsedAsGiven checks that the configured base URL is used as given.
// Some Blockfrost-compatible providers serve the v0 API under another path,
// such as /api/v1, so the constructor must not add or require a version
// suffix.
func TestBaseUrlUsedAsGiven(t *testing.T) {
	tests := []struct {
		name     string
		basePath string
		wantPath string
	}{
		{name: "no path", basePath: "", wantPath: "/blocks/latest"},
		{name: "root slash", basePath: "/", wantPath: "/blocks/latest"},
		{name: "v0 path", basePath: "/api/v0", wantPath: "/api/v0/blocks/latest"},
		{name: "v1 path", basePath: "/api/v1", wantPath: "/api/v1/blocks/latest"},
		{name: "arbitrary path", basePath: "/proxy/blockfrost", wantPath: "/proxy/blockfrost/blocks/latest"},
		{name: "path ending in v0", basePath: "/custom/v0", wantPath: "/custom/v0/blocks/latest"},
		{name: "trailing slash", basePath: "/api/v1/", wantPath: "/api/v1/blocks/latest"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				_, _ = w.Write([]byte(`{"slot":42}`))
			}))
			defer server.Close()

			slot, err := NewBlockFrostChainContext(server.URL+tc.basePath, 0, "").Tip()
			if err != nil {
				t.Fatalf("Tip() error = %v", err)
			}
			if slot != 42 {
				t.Fatalf("Tip() = %d, want 42", slot)
			}
			if gotPath != tc.wantPath {
				t.Fatalf("request path = %q, want %q", gotPath, tc.wantPath)
			}
		})
	}
}

func TestBlockfrostCapabilities(t *testing.T) {
	ctx := NewBlockFrostChainContext("http://localhost", 0, "")
	if !backend.Supports(ctx, backend.CapabilityEvaluateTx|backend.CapabilityScriptCbor) {
		t.Fatalf("Blockfrost capabilities = %b, want evaluation and script lookup", ctx.Capabilities())
	}
	// EvaluateTx honours additionalUtxos via the /evaluate/utxos fallback, and
	// callers pass nil to backends that do not report the capability, so
	// declining it would make that fallback unreachable.
	if !backend.Supports(ctx, backend.CapabilityEvaluateTxAdditionalUtxos) {
		t.Fatal("Blockfrost must report additional-UTxO evaluation support")
	}
}

func testAddress(t *testing.T) common.Address {
	t.Helper()
	var raw [57]byte
	raw[0] = 0x00
	raw[1] = 0xAA
	raw[29] = 0xBB
	addr, err := common.NewAddressFromBytes(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestHydrateUtxoResolvesInlineDatumAndReferenceScript(t *testing.T) {
	script := common.PlutusV2Script([]byte{0x01, 0x02})
	scriptHashHex := hex.EncodeToString(script.Hash().Bytes())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/scripts/"+scriptHashHex+"/cbor" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"cbor": hex.EncodeToString(script),
		})
	}))
	defer server.Close()

	addr := testAddress(t)
	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	// BlockFrost returns inline_datum as a CBOR-encoded hex string.
	// 0x182a is the CBOR encoding of the integer 42.
	wantDatumCbor := []byte{0x18, 0x2a}
	raw := bfAddressUTxO{
		TxHash:              "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OutputIndex:         0,
		Address:             addr.String(),
		Amount:              []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
		DataHash:            common.Blake2b256Hash(wantDatumCbor).String(),
		InlineDatum:         json.RawMessage(`"182a"`),
		ReferenceScriptHash: scriptHashHex,
	}

	utxo, err := ctx.hydrateUtxo(raw, addr)
	if err != nil {
		t.Fatal(err)
	}
	output, ok := utxo.Output.(*babbage.BabbageTransactionOutput)
	if !ok {
		t.Fatalf("unexpected output type %T", utxo.Output)
	}
	if output.Datum() == nil {
		t.Fatal("expected inline datum to be populated")
	}
	// The exact on-chain CBOR bytes must be preserved so the datum hash is unchanged.
	if got := output.Datum().Cbor(); !bytes.Equal(got, wantDatumCbor) {
		t.Fatalf("inline datum CBOR = %x, want %x", got, wantDatumCbor)
	}
	scriptRef := output.ScriptRef()
	if scriptRef == nil {
		t.Fatal("expected reference script to be populated")
	}
	if _, ok := scriptRef.(common.PlutusV2Script); !ok {
		t.Fatalf("expected PlutusV2 reference script, got %T", scriptRef)
	}
}

func TestHydrateUtxoChecksInlineDatumHash(t *testing.T) {
	addr := testAddress(t)
	base := bfAddressUTxO{
		TxHash:      strings.Repeat("a", 64),
		OutputIndex: 0,
		Address:     addr.String(),
		Amount:      []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
		InlineDatum: json.RawMessage(`"182a"`),
	}
	ctx := NewBlockFrostChainContext("https://example.invalid", 0, "")
	for _, tc := range []struct {
		name    string
		hash    string
		wantErr string
	}{
		{"matching", common.Blake2b256Hash([]byte{0x18, 0x2a}).String(), ""},
		{"missing", "", "inline datum is missing its data hash"},
		{"mismatch", strings.Repeat("b", 64), "inline datum hash mismatch"},
		{"short", "abcd", "invalid data hash length"},
		{"invalid hex", "zz", "invalid data hash hex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := base
			raw.DataHash = tc.hash
			utxo, err := ctx.hydrateUtxo(raw, addr)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("hydrateUtxo() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := utxo.Output.Datum().Cbor(); !bytes.Equal(got, []byte{0x18, 0x2a}) {
				t.Fatalf("inline datum CBOR = %x, want 182a", got)
			}
		})
	}
}

func TestUtxosHydratesDuplicateReferenceScriptsOnce(t *testing.T) {
	addr := testAddress(t)
	script := common.PlutusV2Script([]byte{0x01, 0x02})
	scriptHashHex := hex.EncodeToString(script.Hash().Bytes())
	var scriptRequests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/addresses/" + addr.String() + "/utxos":
			if r.URL.Query().Get("page") == "1" {
				_ = json.NewEncoder(w).Encode([]bfAddressUTxO{
					{
						TxHash:              strings.Repeat("a", 64),
						OutputIndex:         0,
						Address:             addr.String(),
						Amount:              []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
						ReferenceScriptHash: scriptHashHex,
					},
					{
						TxHash:              strings.Repeat("b", 64),
						OutputIndex:         1,
						Address:             addr.String(),
						Amount:              []bfAddressAmount{{Unit: "lovelace", Quantity: "2000000"}},
						ReferenceScriptHash: strings.ToUpper(scriptHashHex),
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]bfAddressUTxO{})
		case "/api/v0/scripts/" + scriptHashHex + "/cbor":
			scriptRequests.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"cbor": hex.EncodeToString(script)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	utxos, err := ctx.Utxos(addr)
	if err != nil {
		t.Fatalf("Utxos: %v", err)
	}
	if len(utxos) != 2 {
		t.Fatalf("got %d UTxOs, want 2", len(utxos))
	}
	if got := scriptRequests.Load(); got != 1 {
		t.Fatalf("script requests = %d, want 1", got)
	}
}

func TestUtxosRejectsDuplicateReferences(t *testing.T) {
	addr := testAddress(t)
	row := bfAddressUTxO{
		TxHash: strings.Repeat("a", 64), OutputIndex: 0, Address: addr.String(),
		Amount: []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			_ = json.NewEncoder(w).Encode([]bfAddressUTxO{})
			return
		}
		_ = json.NewEncoder(w).Encode([]bfAddressUTxO{row, row})
	}))
	defer server.Close()
	if _, err := NewBlockFrostChainContext(server.URL, 0, "").Utxos(addr); err == nil {
		t.Fatal("expected duplicate UTxO reference to fail")
	}
}

func TestUtxosReturnsAllProviderPages(t *testing.T) {
	addr := testAddress(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		page, err := strconv.ParseUint(r.URL.Query().Get("page"), 10, 64)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if page > 1001 {
			_ = json.NewEncoder(w).Encode([]bfAddressUTxO{})
			return
		}
		_ = json.NewEncoder(w).Encode([]bfAddressUTxO{{
			TxHash: fmt.Sprintf("%064x", page), OutputIndex: 0,
			Address: addr.String(),
			Amount:  []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
		}})
	}))
	defer server.Close()

	utxos, err := NewBlockFrostChainContext(server.URL, 0, "").Utxos(addr)
	if err != nil {
		t.Fatal(err)
	}
	if len(utxos) != 1001 {
		t.Fatalf("UTxOs = %d, want 1001", len(utxos))
	}
	if got := requests.Load(); got != 1002 {
		t.Fatalf("requests = %d, want 1002", got)
	}
}

func TestUtxosHydratesReferenceScriptsConcurrentlyInResponseOrder(t *testing.T) {
	addr := testAddress(t)
	const txHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	rawUtxos := make([]bfAddressUTxO, maxConcurrentUtxoHydrations+1)
	scripts := make(map[string]common.PlutusV2Script, len(rawUtxos))
	for index := range rawUtxos {
		script := common.PlutusV2Script{0x01, byte(index)}
		scriptHashHex := hex.EncodeToString(script.Hash().Bytes())
		scripts[scriptHashHex] = script
		rawUtxos[index] = bfAddressUTxO{
			TxHash:              txHash,
			OutputIndex:         int64(index),
			Address:             addr.String(),
			Amount:              []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
			ReferenceScriptHash: scriptHashHex,
		}
	}

	var active, maxActive atomic.Int32
	started := make(chan struct{}, len(rawUtxos))
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseScripts := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseScripts)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/addresses/" + addr.String() + "/utxos":
			if r.URL.Query().Get("page") == "1" {
				_ = json.NewEncoder(w).Encode(rawUtxos)
				return
			}
			_ = json.NewEncoder(w).Encode([]bfAddressUTxO{})
			return
		}

		const scriptPrefix = "/api/v0/scripts/"
		if !strings.HasPrefix(r.URL.Path, scriptPrefix) || !strings.HasSuffix(r.URL.Path, "/cbor") {
			http.NotFound(w, r)
			return
		}
		hashHex := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, scriptPrefix), "/cbor")
		script, ok := scripts[hashHex]
		if !ok {
			http.NotFound(w, r)
			return
		}

		current := active.Add(1)
		defer active.Add(-1)
		for {
			observed := maxActive.Load()
			if current <= observed || maxActive.CompareAndSwap(observed, current) {
				break
			}
		}
		started <- struct{}{}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]string{"cbor": hex.EncodeToString(script)})
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	type result struct {
		utxos []common.Utxo
		err   error
	}
	results := make(chan result, 1)
	go func() {
		utxos, err := ctx.Utxos(addr)
		results <- result{utxos: utxos, err: err}
	}()

	for range maxConcurrentUtxoHydrations {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for concurrent script requests")
		}
	}
	if got := maxActive.Load(); got != maxConcurrentUtxoHydrations {
		t.Fatalf("maximum concurrent script requests = %d, want %d", got, maxConcurrentUtxoHydrations)
	}
	releaseScripts()

	res := <-results
	if res.err != nil {
		t.Fatalf("Utxos: %v", res.err)
	}
	if len(res.utxos) != len(rawUtxos) {
		t.Fatalf("got %d UTxOs, want %d", len(res.utxos), len(rawUtxos))
	}
	for index, utxo := range res.utxos {
		if got := utxo.Id.Index(); got != uint32(index) {
			t.Fatalf("UTxO at index %d has output index %d, want %d", index, got, index)
		}
	}
}

func TestUtxosReferenceScriptFailureIncludesUtxoContext(t *testing.T) {
	addr := testAddress(t)
	const txHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const scriptHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/addresses/" + addr.String() + "/utxos":
			if r.URL.Query().Get("page") == "1" {
				_ = json.NewEncoder(w).Encode([]bfAddressUTxO{{
					TxHash:              txHash,
					OutputIndex:         3,
					Address:             addr.String(),
					Amount:              []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
					ReferenceScriptHash: scriptHash,
				}})
				return
			}
			_ = json.NewEncoder(w).Encode([]bfAddressUTxO{})
		case "/api/v0/scripts/" + scriptHash + "/cbor":
			http.Error(w, "script unavailable", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	_, err := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "").Utxos(addr)
	if err == nil {
		t.Fatal("expected Utxos to fail")
	}
	want := "failed to parse UTxO " + txHash + "#3: failed to resolve reference script " + scriptHash
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want context containing %q", err, want)
	}
}

func TestUtxoByRefFillsMissingTxHashOnTxUtxosOutputs(t *testing.T) {
	addr := testAddress(t)
	const txHashHex = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/txs/"+txHashHex+"/utxos" {
			http.NotFound(w, r)
			return
		}
		// Mirror Blockfrost /txs/{hash}/utxos: top-level hash only; outputs omit tx_hash.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hash":   txHashHex,
			"inputs": []any{},
			"outputs": []map[string]any{
				{
					"address":      addr.String(),
					"amount":       []map[string]string{{"unit": "lovelace", "quantity": "2000000"}},
					"output_index": 1,
				},
			},
		})
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "test-project")
	hashBytes, err := hex.DecodeString(txHashHex)
	if err != nil {
		t.Fatal(err)
	}
	var txHash common.Blake2b256
	copy(txHash[:], hashBytes)

	utxo, err := ctx.UtxoByRef(txHash, 1)
	if err != nil {
		t.Fatalf("UtxoByRef: %v", err)
	}
	if utxo == nil {
		t.Fatal("expected utxo")
	}
	if got := hex.EncodeToString(utxo.Id.Id().Bytes()); got != txHashHex {
		t.Fatalf("utxo tx id = %s, want %s", got, txHashHex)
	}
	if utxo.Id.Index() != 1 {
		t.Fatalf("utxo index = %d, want 1", utxo.Id.Index())
	}
	out, ok := utxo.Output.(*babbage.BabbageTransactionOutput)
	if !ok {
		t.Fatalf("unexpected output type %T", utxo.Output)
	}
	if out.OutputAmount.Amount != 2_000_000 {
		t.Fatalf("lovelace = %d, want 2000000", out.OutputAmount.Amount)
	}
}

func TestUtxoByRefRejectsMismatchedResponse(t *testing.T) {
	addr := testAddress(t)
	var requested common.Blake2b256
	requested[0] = 1
	returned := requested
	returned[0] = 2
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hash": hex.EncodeToString(returned.Bytes()),
			"outputs": []map[string]any{{
				"address":      addr.String(),
				"amount":       []map[string]string{{"unit": "lovelace", "quantity": "2000000"}},
				"output_index": 1,
			}},
		})
	}))
	t.Cleanup(server.Close)
	ctx := NewBlockFrostChainContext(server.URL, 0, "")
	if _, err := ctx.UtxoByRef(requested, 1); err == nil {
		t.Fatal("expected mismatched reference to be rejected")
	}
}

func TestEvaluateTxRejectsRedeemerIndexOverflow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/utils/txs/evaluate" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"EvaluationResult": map[string]any{
					"spend:4294967296": map[string]uint64{
						"memory": 1,
						"steps":  1,
					},
				},
				"EvaluationFailure": nil,
			},
		})
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	_, err := ctx.EvaluateTx([]byte{0x84}, nil)
	if err == nil {
		t.Fatal("expected redeemer index overflow error")
	}
}

func TestEvaluateTxSendsHexEncodedBody(t *testing.T) {
	txCbor := []byte{0x84, 0xa3, 0x00}
	var gotBody string
	var gotContentType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/utils/txs/evaluate" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("failed to read request body: %v", err)
		}
		gotBody = string(body)
		gotContentType = r.Header.Get("Content-Type")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","method":"evaluateTransaction","result":[` +
			`{"validator":{"purpose":"spend","index":0},"budget":{"memory":1700,"cpu":476468}}` +
			`],"id":null}`))
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	result, err := ctx.EvaluateTx(txCbor, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotBody != hex.EncodeToString(txCbor) {
		t.Fatalf("request body = %q, want hex-encoded tx CBOR %q", gotBody, hex.EncodeToString(txCbor))
	}
	if gotContentType != "application/cbor" {
		t.Fatalf("Content-Type = %q, want application/cbor", gotContentType)
	}
	key := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu, ok := result[key]; !ok || eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected result %v", result)
	}
}

func TestParseEvaluateTxResponseOgmiosV5(t *testing.T) {
	data := []byte(`{"type":"jsonwsp/response","result":{"EvaluationResult":{` +
		`"spend:0":{"memory":1700,"steps":476468},` +
		`"mint:1":{"memory":250,"steps":1000}` +
		`}}}`)
	result, err := parseEvaluateTxResponse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 results, got %d", len(result))
	}
	spendKey := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu := result[spendKey]; eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected spend budget %+v", eu)
	}
	mintKey := common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 1}
	if eu := result[mintKey]; eu.Memory != 250 || eu.Steps != 1000 {
		t.Fatalf("unexpected mint budget %+v", eu)
	}
}

func TestParseEvaluateTxResponseOgmiosV6(t *testing.T) {
	data := []byte(`{"jsonrpc":"2.0","method":"evaluateTransaction","result":[` +
		`{"validator":{"purpose":"spend","index":0},"budget":{"memory":1700,"cpu":476468}},` +
		`{"validator":{"purpose":"withdraw","index":2},"budget":{"memory":250,"cpu":1000}}` +
		`],"id":null}`)
	result, err := parseEvaluateTxResponse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 results, got %d", len(result))
	}
	spendKey := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu := result[spendKey]; eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected spend budget %+v", eu)
	}
	withdrawKey := common.RedeemerKey{Tag: common.RedeemerTagReward, Index: 2}
	if eu := result[withdrawKey]; eu.Memory != 250 || eu.Steps != 1000 {
		t.Fatalf("unexpected withdraw budget %+v", eu)
	}
}

func TestParseEvaluateTxResponseOgmiosV6Error(t *testing.T) {
	data := []byte(`{"jsonrpc":"2.0","method":"evaluateTransaction",` +
		`"error":{"code":3010,"message":"Some scripts of the transaction terminated with error(s).",` +
		`"data":[{"validator":{"purpose":"spend","index":0},"error":{"code":3011,"message":"boom"}}]},"id":null}`)
	_, err := parseEvaluateTxResponse(data)
	if err == nil {
		t.Fatal("expected evaluation error")
	}
	if !strings.Contains(err.Error(), "3010") {
		t.Fatalf("error should include Ogmios error code, got: %v", err)
	}
}

func TestParseEvaluateTxResponseOgmiosV6PerValidatorError(t *testing.T) {
	data := []byte(`{"jsonrpc":"2.0","result":[` +
		`{"validator":{"purpose":"spend","index":0},"error":{"code":3011,"message":"boom"}}` +
		`],"id":null}`)
	if _, err := parseEvaluateTxResponse(data); err == nil {
		t.Fatal("expected per-validator evaluation error")
	}
}

func TestParseEvaluateTxResponseV5Failure(t *testing.T) {
	data := []byte(`{"result":{"EvaluationFailure":{"ScriptFailures":{"spend:0":["validator failed"]}}}}`)
	if _, err := parseEvaluateTxResponse(data); err == nil {
		t.Fatal("expected evaluation failure error")
	}
}

func TestParseEvaluateTxResponseRejectsUnknownShape(t *testing.T) {
	for _, data := range []string{
		`{"foo":"bar"}`,
		`{}`,
		`{"result":{"SomethingElse":{}}}`,
		`{"result":"oops"}`,
	} {
		t.Run(data, func(t *testing.T) {
			if _, err := parseEvaluateTxResponse([]byte(data)); err == nil {
				t.Fatalf("expected error for unrecognized response %s", data)
			}
		})
	}
}

func TestParseEvaluateTxResponseRejectsEmptyResults(t *testing.T) {
	for _, data := range []string{
		`{"result":[]}`,
		`{"result":{"EvaluationResult":{}}}`,
	} {
		t.Run(data, func(t *testing.T) {
			if _, err := parseEvaluateTxResponse([]byte(data)); err == nil {
				t.Fatalf("expected error for empty evaluation results %s", data)
			}
		})
	}
}

func TestParseEvaluateTxResponseV6RejectsIndexOverflow(t *testing.T) {
	data := []byte(`{"result":[{"validator":{"purpose":"spend","index":4294967296},"budget":{"memory":1,"cpu":1}}]}`)
	if _, err := parseEvaluateTxResponse(data); err == nil {
		t.Fatal("expected redeemer index overflow error")
	}
}

func TestAddressUTxOToUtxoRejectsInvalidAssetUnit(t *testing.T) {
	addr := testAddress(t)
	raw := bfAddressUTxO{
		TxHash:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OutputIndex: 0,
		Address:     addr.String(),
		Amount: []bfAddressAmount{
			{Unit: "lovelace", Quantity: "1000000"},
			{Unit: "abcd", Quantity: "1"},
		},
	}
	if _, err := raw.toUtxo(addr); err == nil {
		t.Fatal("expected invalid asset unit error")
	}
}

func TestAddressUTxOToUtxoRejectsNegativeAssetQuantity(t *testing.T) {
	addr := testAddress(t)
	raw := bfAddressUTxO{
		TxHash:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OutputIndex: 0,
		Address:     addr.String(),
		Amount: []bfAddressAmount{
			{Unit: "lovelace", Quantity: "1000000"},
			{Unit: "00000000000000000000000000000000000000000000000000000001", Quantity: "-1"},
		},
	}
	if _, err := raw.toUtxo(addr); err == nil {
		t.Fatal("expected negative asset quantity error")
	}
}

// TestAddressUTxOToUtxoRejectsOutputIndexOutOfRange pins both range guards in
// toUtxo. bfAddressUTxO.OutputIndex is int64 rather than int precisely so this
// test is expressible everywhere: with an int field the overflow literal does
// not compile at GOARCH=386, and the guard it exercises would be dead code
// there because a 32-bit int cannot hold a value above the uint32 range.
func TestAddressUTxOToUtxoRejectsOutputIndexOutOfRange(t *testing.T) {
	addr := testAddress(t)
	for _, index := range []int64{-1, int64(math.MaxUint32) + 1} {
		raw := bfAddressUTxO{
			TxHash:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			OutputIndex: index,
			Address:     addr.String(),
			Amount:      []bfAddressAmount{{Unit: "lovelace", Quantity: "1000000"}},
		}
		if _, err := raw.toUtxo(addr); err == nil {
			t.Fatalf("expected rejection of output index %d", index)
		}
	}
}

// TestAddressUTxODecodesOutputIndexAboveUint32 covers the guard through the
// path a real Blockfrost response takes. The out-of-range output_index must
// survive JSON decoding and then be rejected by toUtxo on every architecture;
// an int field would instead fail inside json.Unmarshal on 32-bit builds, so
// the domain guard would never run and the error would be a decode error.
func TestAddressUTxODecodesOutputIndexAboveUint32(t *testing.T) {
	addr := testAddress(t)
	body := []byte(`{
		"tx_hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"output_index": 4294967296,
		"amount": [{"unit": "lovelace", "quantity": "1000000"}]
	}`)
	var raw bfAddressUTxO
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("failed to decode output_index above uint32 range: %v", err)
	}
	if want := int64(math.MaxUint32) + 1; raw.OutputIndex != want {
		t.Fatalf("OutputIndex = %d, want %d", raw.OutputIndex, want)
	}
	if _, err := raw.toUtxo(addr); err == nil {
		t.Fatal("expected output index overflow error")
	}
}

// bfGenesisBody returns a /genesis response as specified by Blockfrost's
// OpenAPI schema, with the `system_start` field present in the response if the
// `systemStart` variable is not empty.
func bfGenesisBody(systemStart string) string {
	fields := []string{
		`"active_slots_coefficient":0.05`,
		`"update_quorum":5`,
		`"max_lovelace_supply":"45000000000000000"`,
		`"network_magic":42`,
		`"epoch_length":432000`,
		`"slots_per_kes_period":129600`,
		`"slot_length":1`,
		`"max_kes_evolutions":62`,
		`"security_param":2160`,
	}
	if systemStart != "" {
		fields = append(fields, `"system_start":`+systemStart)
	}
	return "{" + strings.Join(fields, ",") + "}"
}

// serveBfGenesis serves a `/genesis` test fixture using an [*httptest.Server].
func serveBfGenesis(t *testing.T, body string) *BlockFrostChainContext {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/genesis" {
			t.Errorf("unexpected path %q; want /genesis", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return NewBlockFrostChainContext(server.URL, 0, "")
}

// TestGenesisParamsReadsSystemStart guards against the regression introduced
// by v2 which silently discarded the `system_start` field.
func TestGenesisParamsReadsSystemStart(t *testing.T) {
	ctx := serveBfGenesis(t, bfGenesisBody("1796079600"))

	gp, err := ctx.GenesisParams()
	if err != nil {
		t.Fatalf("GenesisParams() error = %v", err)
	}
	want := backend.GenesisParameters{
		ActiveSlotsCoefficient: 0.05,
		UpdateQuorum:           5,
		MaxLovelaceSupply:      "45000000000000000",
		NetworkMagic:           42,
		EpochLength:            432000,
		SystemStart:            1796079600,
		SlotsPerKesPeriod:      129600,
		SlotLength:             1,
		MaxKesEvolutions:       62,
		SecurityParam:          2160,
	}
	if gp != want {
		t.Fatalf("GenesisParams() = %+v, want %+v", gp, want)
	}
}

func TestGenesisParamsRejectsInvalidSystemStart(t *testing.T) {
	for name, systemStart := range map[string]string{
		"missing":    "",
		"null":       "null",
		"zero":       "0",
		"negative":   "-1",
		"fractional": "1506203091.5",
		"string":     `"1506203091"`,
		"overflow":   "9223372036854775808",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := serveBfGenesis(t, bfGenesisBody(systemStart))
			gp, err := ctx.GenesisParams()
			if err == nil {
				t.Fatalf("GenesisParams() = %+v, want an error", gp)
			}
		})
	}
}

// TestProtocolParamsParsesRefScriptCostPerByte verifies that the BlockFrost
// min_fee_ref_script_cost_per_byte field is parsed into MinFeeRefScriptCostPerByte
// and surfaced via RefScriptFeePerByte(), so the Conway reference-script fee is
// actually charged (not silently zero) when BlockFrost supplies the price.
func TestProtocolParamsParsesRefScriptCostPerByte(t *testing.T) {
	const body = `{
		"min_fee_a": 44,
		"min_fee_b": 155381,
		"price_mem": 0.0577,
		"price_step": 0.0000721,
		"max_tx_size": 16384,
		"coins_per_utxo_size": "4310",
		"collateral_percent": 150,
		"max_collateral_inputs": 3,
		"min_fee_ref_script_cost_per_byte": 15
	}`

	var raw bfProtocolParams
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	pp, err := raw.toProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	if got := pp.MinFeeRefScriptCostPerByte; got != 15 {
		t.Fatalf("MinFeeRefScriptCostPerByte = %v, want 15", got)
	}
	if got := pp.RefScriptFeePerByte(); got != 15 {
		t.Fatalf("RefScriptFeePerByte() = %v, want 15", got)
	}
	if got, want := pp.RefScriptFeePerByteRational(), big.NewRat(15, 1); got.Cmp(want) != 0 {
		t.Fatalf("RefScriptFeePerByteRational() = %s, want %s", got, want)
	}
}

func TestProtocolParamsRejectsMissingFeeFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"coefficient", `{"min_fee_b":1,"price_mem":0.1,"price_step":0.1}`},
		{"constant", `{"min_fee_a":1,"price_mem":0.1,"price_step":0.1}`},
		{"memory price", `{"min_fee_a":1,"min_fee_b":1,"price_step":0.1}`},
		{"step price", `{"min_fee_a":1,"min_fee_b":1,"price_mem":0.1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw bfProtocolParams
			if err := json.Unmarshal([]byte(tc.body), &raw); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.toProtocolParams(); err == nil {
				t.Fatal("expected missing fee parameter to be rejected")
			}
		})
	}
}

func TestProtocolParamsPreservesFractionalRefScriptCostPerByte(t *testing.T) {
	const body = `{
		"min_fee_a": 44,
		"min_fee_b": 155381,
		"price_mem": 0.0577,
		"price_step": 0.0000721,
		"max_tx_size": 16384,
		"coins_per_utxo_size": "4310",
		"collateral_percent": 150,
		"max_collateral_inputs": 3,
		"min_fee_ref_script_cost_per_byte": 15.125
	}`

	var raw bfProtocolParams
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	pp, err := raw.toProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := pp.RefScriptFeePerByteRational(), big.NewRat(121, 8); got.Cmp(want) != 0 {
		t.Fatalf("RefScriptFeePerByteRational() = %s, want %s", got, want)
	}
}

func TestProtocolParamsPrefersCostModelsRaw(t *testing.T) {
	const body = `{
		"min_fee_a": 44,
		"min_fee_b": 155381,
		"price_mem": 0.0577,
		"price_step": 0.0000721,
		"max_tx_size": 16384,
		"coins_per_utxo_size": "4310",
		"collateral_percent": 150,
		"max_collateral_inputs": 3,
		"cost_models": {
			"PlutusV3": {"addInteger-cpu-arguments-intercept": 1, "addInteger-cpu-arguments-slope": 2}
		},
		"cost_models_raw": {
			"PlutusV3": [100, 200, 300, 400],
			"PlutusV4": [500, 600]
		}
	}`

	var raw bfProtocolParams
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	pp, err := raw.toProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	got := pp.CostModels["PlutusV3"]
	if len(got) != 4 || got[0] != 100 || got[3] != 400 {
		t.Fatalf("expected cost_models_raw values, got %v", got)
	}
	if got := pp.CostModels["PlutusV4"]; len(got) != 2 || got[0] != 500 || got[1] != 600 {
		t.Fatalf("expected PlutusV4 cost_models_raw values, got %v", got)
	}
}

func TestProtocolParamsFallsBackToArrayCostModels(t *testing.T) {
	const body = `{
		"min_fee_a": 44,
		"min_fee_b": 155381,
		"price_mem": 0.0577,
		"price_step": 0.0000721,
		"max_tx_size": 16384,
		"coins_per_utxo_size": "4310",
		"collateral_percent": 150,
		"max_collateral_inputs": 3,
		"cost_models": {
			"PlutusV2": [9, 8, 7]
		}
	}`

	var raw bfProtocolParams
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	pp, err := raw.toProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	got := pp.CostModels["PlutusV2"]
	if len(got) != 3 || got[0] != 9 {
		t.Fatalf("expected array cost_models fallback, got %v", got)
	}
}

func TestProtocolParamsRejectsNamedCostModelParameters(t *testing.T) {
	coefficient, constant := int64(44), int64(155381)
	memoryPrice, stepPrice := 0.0577, 0.0000721
	raw := bfProtocolParams{
		MinFeeA:    &coefficient,
		MinFeeB:    &constant,
		PriceMem:   &memoryPrice,
		PriceStep:  &stepPrice,
		CostModels: json.RawMessage(`{"PlutusV3":{"addInteger-cpu-arguments-intercept":1,"addInteger-cpu-arguments-slope":2}}`),
	}
	if _, err := raw.toProtocolParams(); err == nil || !strings.Contains(err.Error(), "integer arrays") {
		t.Fatalf("toProtocolParams() error = %v, want integer-array cost model error", err)
	}
}

// sampleCommonUtxo builds a resolved gouroboros UTxO for additional-UTxO
// request-shaping tests: a known tx ref, address, lovelace coin, one native
// asset, and a PlutusV2 reference script.
func sampleCommonUtxo(t *testing.T) common.Utxo {
	t.Helper()
	var txId common.Blake2b256
	for i := range txId {
		txId[i] = 0x11
	}
	input := shelley.ShelleyTransactionInput{TxId: txId, OutputIndex: 3}

	var policyId common.Blake2b224
	for i := range policyId {
		policyId[i] = 0xAB
	}
	assetName := []byte("TOKEN")
	assetData := map[common.Blake2b224]map[cbor.ByteString]*big.Int{
		policyId: {cbor.NewByteString(assetName): big.NewInt(42)},
	}
	ma := common.NewMultiAsset[common.MultiAssetTypeOutput](assetData)

	output := babbage.BabbageTransactionOutput{
		OutputAddress: testAddress(t),
		OutputAmount: mary.MaryTransactionOutputValue{
			Amount: 1_500_000,
			Assets: &ma,
		},
		TxOutScriptRef: &common.ScriptRef{
			Type:   common.ScriptRefTypePlutusV2,
			Script: common.PlutusV2Script([]byte{0x49, 0x48, 0x01, 0x00}),
		},
	}
	return common.Utxo{Id: input, Output: &output}
}

func TestBuildEvalUtxosRequestShape(t *testing.T) {
	txCbor := []byte{0x84, 0xa3, 0x00}
	body, err := buildEvalUtxosRequest(txCbor, []common.Utxo{sampleCommonUtxo(t)})
	if err != nil {
		t.Fatal(err)
	}

	// Decode generically to assert exact JSON keys and casing.
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	var cborField string
	if err := json.Unmarshal(req["cbor"], &cborField); err != nil {
		t.Fatalf("cbor field: %v", err)
	}
	if cborField != hex.EncodeToString(txCbor) {
		t.Fatalf("cbor = %q, want %q", cborField, hex.EncodeToString(txCbor))
	}

	var set []json.RawMessage
	if err := json.Unmarshal(req["additionalUtxoSet"], &set); err != nil {
		t.Fatalf("additionalUtxoSet field: %v", err)
	}
	if len(set) != 1 {
		t.Fatalf("additionalUtxoSet len = %d, want 1", len(set))
	}

	// Each item is a [txIn, txOut] pair.
	var pair []json.RawMessage
	if err := json.Unmarshal(set[0], &pair); err != nil {
		t.Fatalf("pair: %v", err)
	}
	if len(pair) != 2 {
		t.Fatalf("pair len = %d, want 2", len(pair))
	}

	var txIn map[string]any
	if err := json.Unmarshal(pair[0], &txIn); err != nil {
		t.Fatalf("txIn: %v", err)
	}
	if txIn["txId"] != strings.Repeat("11", 32) {
		t.Fatalf("txIn.txId = %v", txIn["txId"])
	}
	if txIn["index"] != float64(3) {
		t.Fatalf("txIn.index = %v, want 3", txIn["index"])
	}

	var txOut map[string]json.RawMessage
	if err := json.Unmarshal(pair[1], &txOut); err != nil {
		t.Fatalf("txOut: %v", err)
	}
	if _, ok := txOut["address"]; !ok {
		t.Fatal("txOut missing address")
	}
	// datum_hash / datum must be absent (omitempty) for a script-only output.
	if _, ok := txOut["datumHash"]; ok {
		t.Fatal("txOut should not contain camelCase datumHash")
	}
	if _, ok := txOut["datum_hash"]; ok {
		t.Fatal("txOut should not contain datum_hash")
	}
	if _, ok := txOut["datum"]; ok {
		t.Fatal("txOut should not contain datum")
	}

	var value struct {
		Coins  int64            `json:"coins"`
		Assets map[string]int64 `json:"assets"`
	}
	if err := json.Unmarshal(txOut["value"], &value); err != nil {
		t.Fatalf("value: %v", err)
	}
	if value.Coins != 1_500_000 {
		t.Fatalf("coins = %d, want 1500000", value.Coins)
	}
	assetKey := strings.Repeat("ab", 28) + "." + hex.EncodeToString([]byte("TOKEN"))
	if value.Assets[assetKey] != 42 {
		t.Fatalf("assets[%q] = %d, want 42", assetKey, value.Assets[assetKey])
	}

	// Script must be tagged under "plutus:v2" with the raw script bytes (base16).
	var script map[string]string
	if err := json.Unmarshal(txOut["script"], &script); err != nil {
		t.Fatalf("script: %v", err)
	}
	wantScriptHex := hex.EncodeToString([]byte{0x49, 0x48, 0x01, 0x00})
	if script["plutus:v2"] != wantScriptHex {
		t.Fatalf("script[plutus:v2] = %q, want %q", script["plutus:v2"], wantScriptHex)
	}
	if _, ok := script["plutus:v1"]; ok {
		t.Fatal("script should not contain plutus:v1")
	}
	if _, ok := script["plutus:v3"]; ok {
		t.Fatal("script should not contain plutus:v3")
	}
}

func TestBfAdditionalUtxoItemFromUtxoRejectsMissingFields(t *testing.T) {
	valid := sampleAdaOnlyUtxo(t)
	var typedNilInput *shelley.ShelleyTransactionInput
	var typedNilOutput *babbage.BabbageTransactionOutput

	tests := []struct {
		name    string
		utxo    common.Utxo
		wantErr string
	}{
		{
			name:    "nil transaction input",
			utxo:    common.Utxo{Output: valid.Output},
			wantErr: "missing transaction input",
		},
		{
			name:    "typed nil transaction input",
			utxo:    common.Utxo{Id: typedNilInput, Output: valid.Output},
			wantErr: "missing transaction input",
		},
		{
			name:    "nil transaction output",
			utxo:    common.Utxo{Id: valid.Id},
			wantErr: "missing transaction output",
		},
		{
			name:    "typed nil transaction output",
			utxo:    common.Utxo{Id: valid.Id, Output: typedNilOutput},
			wantErr: "missing transaction output",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := bfAdditionalUtxoItemFromUtxo(test.utxo); err == nil {
				t.Fatal("expected malformed UTxO error")
			} else if !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %q, want substring %q", err, test.wantErr)
			}
		})
	}
}

func TestBuildEvalUtxosRequestHashOnlyDatum(t *testing.T) {
	var txId common.Blake2b256
	for i := range txId {
		txId[i] = 0x22
	}
	var datumHash common.Blake2b256
	for i := range datumHash {
		datumHash[i] = 0xCD
	}
	// Encode a hash-only datum option ([0, hash]).
	datumCbor, err := cbor.Encode([]any{0, datumHash})
	if err != nil {
		t.Fatal(err)
	}
	var opt babbage.BabbageTransactionOutputDatumOption
	if err := opt.UnmarshalCBOR(datumCbor); err != nil {
		t.Fatal(err)
	}
	output := babbage.BabbageTransactionOutput{
		OutputAddress: testAddress(t),
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 2_000_000},
		DatumOption:   &opt,
	}
	utxo := common.Utxo{
		Id:     shelley.ShelleyTransactionInput{TxId: txId, OutputIndex: 0},
		Output: &output,
	}

	body, err := buildEvalUtxosRequest([]byte{0x00}, []common.Utxo{utxo})
	if err != nil {
		t.Fatal(err)
	}
	txOut := decodeSingleTxOut(t, body)

	// The hash-only datum must surface under snake_case "datum_hash" and there
	// must be no inline "datum".
	var datumHashField string
	if err := json.Unmarshal(txOut["datum_hash"], &datumHashField); err != nil {
		t.Fatalf("datum_hash field: %v", err)
	}
	if datumHashField != strings.Repeat("cd", 32) {
		t.Fatalf("datum_hash = %q, want %q", datumHashField, strings.Repeat("cd", 32))
	}
	if _, ok := txOut["datum"]; ok {
		t.Fatal("hash-only datum must not emit inline datum")
	}
	if _, ok := txOut["datumHash"]; ok {
		t.Fatal("must not emit camelCase datumHash")
	}
}

func TestBuildEvalUtxosRequestInlineDatum(t *testing.T) {
	var txId common.Blake2b256
	for i := range txId {
		txId[i] = 0x33
	}
	// Inline datum option [1, #6.24(<datum cbor>)]; datum is a simple integer 1.
	innerDatumCbor := []byte{0x01}
	optCbor, err := cbor.Encode([]any{1, cbor.Tag{Number: 24, Content: innerDatumCbor}})
	if err != nil {
		t.Fatal(err)
	}
	var opt babbage.BabbageTransactionOutputDatumOption
	if err := opt.UnmarshalCBOR(optCbor); err != nil {
		t.Fatal(err)
	}
	output := babbage.BabbageTransactionOutput{
		OutputAddress: testAddress(t),
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 2_000_000},
		DatumOption:   &opt,
	}
	utxo := common.Utxo{
		Id:     shelley.ShelleyTransactionInput{TxId: txId, OutputIndex: 0},
		Output: &output,
	}

	body, err := buildEvalUtxosRequest([]byte{0x00}, []common.Utxo{utxo})
	if err != nil {
		t.Fatal(err)
	}
	txOut := decodeSingleTxOut(t, body)

	// An inline datum must surface under "datum" as the datum CBOR hex, and not
	// as "datum_hash".
	var datumField string
	if err := json.Unmarshal(txOut["datum"], &datumField); err != nil {
		t.Fatalf("datum field: %v", err)
	}
	if datumField != hex.EncodeToString(innerDatumCbor) {
		t.Fatalf("datum = %q, want %q", datumField, hex.EncodeToString(innerDatumCbor))
	}
	if _, ok := txOut["datumHash"]; ok {
		t.Fatal("inline datum must not emit camelCase datumHash")
	}
	if _, ok := txOut["datum_hash"]; ok {
		t.Fatal("inline datum must not emit datum_hash")
	}
}

func TestBfScriptRefFromScriptRejectsNativeScript(t *testing.T) {
	if _, err := bfScriptRefFromScript(common.NativeScript{}); err == nil {
		t.Fatal("expected unsupported native script error")
	}
}

func TestBfScriptRefFromScriptLanguageDetection(t *testing.T) {
	raw := []byte{0x49, 0x48, 0x01, 0x00}
	wantHex := hex.EncodeToString(raw)

	v1, err := bfScriptRefFromScript(common.PlutusV1Script(raw))
	if err != nil {
		t.Fatal(err)
	}
	if v1.PlutusV1 == nil || *v1.PlutusV1 != wantHex || v1.PlutusV2 != nil || v1.PlutusV3 != nil {
		t.Fatalf("v1 mis-tagged: %+v", v1)
	}
	v3, err := bfScriptRefFromScript(common.PlutusV3Script(raw))
	if err != nil {
		t.Fatal(err)
	}
	if v3.PlutusV3 == nil || *v3.PlutusV3 != wantHex || v3.PlutusV1 != nil || v3.PlutusV2 != nil || v3.PlutusV4 != nil {
		t.Fatalf("v3 mis-tagged: %+v", v3)
	}
	v4, err := bfScriptRefFromScript(common.PlutusV4Script(raw))
	if err != nil {
		t.Fatal(err)
	}
	if v4.PlutusV4 == nil || *v4.PlutusV4 != wantHex || v4.PlutusV1 != nil || v4.PlutusV2 != nil || v4.PlutusV3 != nil {
		t.Fatalf("v4 mis-tagged: %+v", v4)
	}
}

func TestScriptRefFromHashDetectsPlutusV4(t *testing.T) {
	script := common.PlutusV4Script([]byte{0x49, 0x48, 0x01, 0x00})
	ref, err := scriptutil.ScriptRefFromHash(script.Hash(), script)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Type != common.ScriptRefTypePlutusV4 {
		t.Fatalf("script ref type = %d, want %d", ref.Type, common.ScriptRefTypePlutusV4)
	}
	if _, ok := ref.Script.(common.PlutusV4Script); !ok {
		t.Fatalf("expected PlutusV4 script, got %T", ref.Script)
	}
}

func TestBuildEvalUtxosRequestRejectsOverflowQuantity(t *testing.T) {
	var txId common.Blake2b256
	var policyId common.Blake2b224
	for i := range policyId {
		policyId[i] = 0x01
	}
	overflow := new(big.Int).Add(new(big.Int).SetUint64(math.MaxInt64), big.NewInt(1))
	assetData := map[common.Blake2b224]map[cbor.ByteString]*big.Int{
		policyId: {cbor.NewByteString(nil): overflow},
	}
	ma := common.NewMultiAsset[common.MultiAssetTypeOutput](assetData)
	output := babbage.BabbageTransactionOutput{
		OutputAddress: testAddress(t),
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 1, Assets: &ma},
	}
	utxo := common.Utxo{
		Id:     shelley.ShelleyTransactionInput{TxId: txId, OutputIndex: 0},
		Output: &output,
	}
	if _, err := buildEvalUtxosRequest([]byte{0x00}, []common.Utxo{utxo}); err == nil {
		t.Fatal("expected overflow asset quantity to be rejected")
	}
}

func TestEvaluateTxPrefersSimpleEndpointWhenAdditionalUtxosProvided(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path != "/api/v0/utils/txs/evaluate" {
			t.Errorf("unexpected path %q; simple evaluate should succeed without /evaluate/utxos", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"result":{"EvaluationResult":{"spend:0":{"memory":1700,"steps":476468}}}}`))
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	result, err := ctx.EvaluateTx([]byte{0x84}, []common.Utxo{sampleCommonUtxo(t)})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != "/api/v0/utils/txs/evaluate" {
		t.Fatalf("paths = %v, want single /api/v0/utils/txs/evaluate", paths)
	}
	key := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu := result[key]; eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected ExUnits %+v", eu)
	}
}

func TestEvaluateTxRejectsMalformedAdditionalUtxosBeforeRequest(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	valid := sampleAdaOnlyUtxo(t)
	tests := []struct {
		name    string
		utxo    common.Utxo
		wantErr string
	}{
		{
			name:    "missing transaction input",
			utxo:    common.Utxo{Output: valid.Output},
			wantErr: "missing transaction input",
		},
		{
			name:    "missing transaction output",
			utxo:    common.Utxo{Id: valid.Id},
			wantErr: "missing transaction output",
		},
	}

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ctx.EvaluateTx([]byte{0x84}, []common.Utxo{test.utxo}); err == nil {
				t.Fatal("expected malformed UTxO error")
			} else if !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %q, want substring %q", err, test.wantErr)
			}
		})
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want 0", requests)
	}
}

func TestEvaluateTxFallsBackToUtxosOnMissingInputs(t *testing.T) {
	prevRetries, prevWait := evaluateSimpleRetries, evaluateSimpleRetryWait
	evaluateSimpleRetries, evaluateSimpleRetryWait = 2, 0
	defer func() {
		evaluateSimpleRetries, evaluateSimpleRetryWait = prevRetries, prevWait
	}()

	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v0/utils/txs/evaluate":
			// Mimic Ogmios/Blockfrost reporting unknown inputs on the simple path.
			_, _ = w.Write([]byte(`{"result":{"EvaluationFailure":{"UnknownInputs":["abc#0"]}}}`))
		case "/api/v0/utils/txs/evaluate/utxos":
			_, _ = w.Write([]byte(`{"result":{"EvaluationResult":{"spend:0":{"memory":1700,"steps":476468}}}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	// ADA-only additional UTxO: fallback to /evaluate/utxos is allowed.
	result, err := ctx.EvaluateTx([]byte{0x84}, []common.Utxo{sampleAdaOnlyUtxo(t)})
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{
		"/api/v0/utils/txs/evaluate",
		"/api/v0/utils/txs/evaluate",
		"/api/v0/utils/txs/evaluate/utxos",
	}
	if len(paths) != len(wantPaths) {
		t.Fatalf("paths = %v, want %v", paths, wantPaths)
	}
	for i := range wantPaths {
		if paths[i] != wantPaths[i] {
			t.Fatalf("paths = %v, want %v", paths, wantPaths)
		}
	}
	key := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu := result[key]; eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected ExUnits %+v", eu)
	}
}

// TestEvaluateTxAdditionalUtxosReachableThroughCapabilityGate pins the link
// between Capabilities() and the /evaluate/utxos fallback. Callers check
// CapabilityEvaluateTxAdditionalUtxos and substitute nil when it is absent, so
// declining the capability leaves the fallback dead code and chained or
// indexing-lagged inputs fail with the original missing-inputs error. This
// reproduces that gate rather than trusting the fallback test above, which
// calls EvaluateTx directly and so passes either way.
func TestEvaluateTxAdditionalUtxosReachableThroughCapabilityGate(t *testing.T) {
	prevRetries, prevWait := evaluateSimpleRetries, evaluateSimpleRetryWait
	evaluateSimpleRetries, evaluateSimpleRetryWait = 1, 0
	defer func() {
		evaluateSimpleRetries, evaluateSimpleRetryWait = prevRetries, prevWait
	}()

	var usedFallback atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/utils/txs/evaluate":
			_, _ = w.Write([]byte(`{"result":{"EvaluationFailure":{"UnknownInputs":["abc#0"]}}}`))
		case "/api/v0/utils/txs/evaluate/utxos":
			usedFallback.Store(true)
			_, _ = w.Write([]byte(`{"result":{"EvaluationResult":{"spend:0":{"memory":1700,"steps":476468}}}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")

	// Mirror the caller-side gate in Apollo's execution-unit estimation.
	additionalUtxos := []common.Utxo{sampleAdaOnlyUtxo(t)}
	if !backend.Supports(ctx, backend.CapabilityEvaluateTxAdditionalUtxos) {
		additionalUtxos = nil
	}
	result, err := ctx.EvaluateTx([]byte{0x84}, additionalUtxos)
	if err != nil {
		t.Fatal(err)
	}
	if !usedFallback.Load() {
		t.Fatal("/evaluate/utxos not reached through the capability gate")
	}
	key := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu := result[key]; eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected ExUnits %+v", eu)
	}
}

func TestEvaluateTxRetriesSimpleWhenAdditionalUtxosHaveAssets(t *testing.T) {
	prevRetries, prevWait := evaluateSimpleRetries, evaluateSimpleRetryWait
	evaluateSimpleRetries, evaluateSimpleRetryWait = 3, 0
	defer func() {
		evaluateSimpleRetries, evaluateSimpleRetryWait = prevRetries, prevWait
	}()

	var paths []string
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path != "/api/v0/utils/txs/evaluate" {
			t.Errorf("unexpected path %q; asset-bearing UTxOs must not use /evaluate/utxos", r.URL.Path)
			return
		}
		attempts++
		if attempts < 3 {
			_, _ = w.Write([]byte(`{"result":{"EvaluationFailure":{"UnknownInputs":["abc#0"]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"EvaluationResult":{"spend:0":{"memory":1700,"steps":476468}}}}`))
	}))
	defer server.Close()

	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")
	result, err := ctx.EvaluateTx([]byte{0x84}, []common.Utxo{sampleCommonUtxo(t)})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 3 {
		t.Fatalf("simple attempts = %d, want 3", attempts)
	}
	for _, p := range paths {
		if p != "/api/v0/utils/txs/evaluate" {
			t.Fatalf("paths = %v, want only simple evaluate", paths)
		}
	}
	key := common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}
	if eu := result[key]; eu.Memory != 1700 || eu.Steps != 476468 {
		t.Fatalf("unexpected ExUnits %+v", eu)
	}
}

func TestParseEvaluateTxResponseOgmiosFault(t *testing.T) {
	data := []byte(`{"type":"jsonwsp/fault","version":"1.0","servicename":"ogmios",` +
		`"fault":{"code":"client","string":"Invalid request: failed to decode payload from base64 or base16."}}`)
	_, err := parseEvaluateTxResponse(data)
	if err == nil {
		t.Fatal("expected fault error")
	}
	if !strings.Contains(err.Error(), "failed to decode payload") {
		t.Fatalf("error should include fault string, got: %v", err)
	}
}

func TestIsMissingInputsEvalError(t *testing.T) {
	if !isMissingInputsEvalError(errors.New(`script evaluation failed: {"UnknownInputs":[]}`)) {
		t.Fatal("expected UnknownInputs to match")
	}
	if isMissingInputsEvalError(errors.New(`ogmios evaluate fault (client): failed to decode payload from base64 or base16`)) {
		t.Fatal("decode fault must not trigger utxos fallback")
	}
}

// sampleAdaOnlyUtxo builds a resolved ADA-only UTxO suitable for the
// /evaluate/utxos fallback path (no native assets).
func sampleAdaOnlyUtxo(t *testing.T) common.Utxo {
	t.Helper()
	var txId common.Blake2b256
	for i := range txId {
		txId[i] = 0x44
	}
	output := babbage.BabbageTransactionOutput{
		OutputAddress: testAddress(t),
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 2_000_000},
	}
	return common.Utxo{
		Id:     shelley.ShelleyTransactionInput{TxId: txId, OutputIndex: 0},
		Output: &output,
	}
}

// decodeSingleTxOut decodes an eval request body and returns the txOut of its
// single additional-UTxO item.
func decodeSingleTxOut(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	var set []json.RawMessage
	if err := json.Unmarshal(req["additionalUtxoSet"], &set); err != nil {
		t.Fatalf("additionalUtxoSet: %v", err)
	}
	if len(set) != 1 {
		t.Fatalf("additionalUtxoSet len = %d, want 1", len(set))
	}
	var pair []json.RawMessage
	if err := json.Unmarshal(set[0], &pair); err != nil {
		t.Fatalf("pair: %v", err)
	}
	if len(pair) != 2 {
		t.Fatalf("pair len = %d, want 2", len(pair))
	}
	var txOut map[string]json.RawMessage
	if err := json.Unmarshal(pair[1], &txOut); err != nil {
		t.Fatalf("txOut: %v", err)
	}
	return txOut
}

func TestProtocolParamsParsesProtocolVersion(t *testing.T) {
	var raw bfProtocolParams
	if err := json.Unmarshal([]byte(`{"protocol_major_ver": 12, "protocol_minor_ver": 1, "min_fee_a": 44, "min_fee_b": 155381, "price_mem": 0.0577, "price_step": 0.0000721}`), &raw); err != nil {
		t.Fatal(err)
	}
	pp, err := raw.toProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	if pp.ProtocolMajorVersion != 12 || pp.ProtocolMinorVersion != 1 {
		t.Fatalf("protocol version = %d.%d, want 12.1", pp.ProtocolMajorVersion, pp.ProtocolMinorVersion)
	}
}

func TestProtocolParamsRejectsOutOfRangeProtocolVersion(t *testing.T) {
	for _, body := range []string{
		`{"protocol_major_ver": -1}`,
		`{"protocol_minor_ver": 2147483648}`,
	} {
		var raw bfProtocolParams
		if err := json.Unmarshal([]byte(body), &raw); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.toProtocolParams(); err == nil {
			t.Fatalf("expected an error for %s", body)
		}
	}
}

// TestProtocolParamsCachedAndCopied checks that repeated reads are served from
// the cache and that mutating a returned value, including its reference-script
// price, cannot reach the cached copy.
func TestProtocolParamsCachedAndCopied(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/epochs/latest/parameters" {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		_, _ = io.WriteString(w, `{
			"min_fee_a": 44,
			"min_fee_b": 155381,
			"max_tx_size": 16384,
			"coins_per_utxo_size": "4310",
			"collateral_percent": 150,
			"max_collateral_inputs": 3,
			"cost_models_raw": {"PlutusV3": [100788, 420, 1]},
			"min_fee_ref_script_cost_per_byte": 15,
			"price_mem": 0.0577,
			"price_step": 0.0000721
		}`)
	}))
	defer server.Close()
	ctx := NewBlockFrostChainContext(server.URL+"/api/v0", 0, "")

	first, err := ctx.ProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	first.CostModels["PlutusV3"][0] = -1
	first.MinFeeRefScriptCostPerByteRational.SetInt64(-1)

	second, err := ctx.ProtocolParams()
	if err != nil {
		t.Fatal(err)
	}
	if got := second.CostModels["PlutusV3"][0]; got != 100788 {
		t.Fatalf("cached cost model entry = %d, want 100788", got)
	}
	if got := second.MinFeeRefScriptCostPerByteRational; got.Cmp(big.NewRat(15, 1)) != 0 {
		t.Fatalf("cached ref script price = %s, want 15", got)
	}
	if _, err := ctx.MaxTxFee(); err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("made %d parameter requests, want 1", n)
	}
}
