package utxorpc

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/mary"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	cardano "github.com/utxorpc/go-codegen/utxorpc/v1/cardano"
	query "github.com/utxorpc/go-codegen/utxorpc/v1/query"
	submit "github.com/utxorpc/go-codegen/utxorpc/v1/submit"
	syncpb "github.com/utxorpc/go-codegen/utxorpc/v1/sync"
	alphacardano "github.com/utxorpc/go-codegen/utxorpc/v1alpha/cardano"
	alphaquery "github.com/utxorpc/go-codegen/utxorpc/v1alpha/query"
	alphasubmit "github.com/utxorpc/go-codegen/utxorpc/v1alpha/submit"
	alphasync "github.com/utxorpc/go-codegen/utxorpc/v1alpha/sync"
	betaquery "github.com/utxorpc/go-codegen/utxorpc/v1beta/query"
	betasubmit "github.com/utxorpc/go-codegen/utxorpc/v1beta/submit"
	betasync "github.com/utxorpc/go-codegen/utxorpc/v1beta/sync"
)

// versionTestAddress builds a synthetic mainnet address for driving Utxos().
func versionTestAddress(t *testing.T) common.Address {
	t.Helper()
	payment := make([]byte, 28)
	stake := make([]byte, 28)
	for i := range payment {
		payment[i] = 0xaa
		stake[i] = 0xbb
	}
	addr, err := common.NewAddressFromParts(
		common.AddressTypeKeyKey, 1, payment, stake,
	)
	if err != nil {
		t.Fatalf("build test address: %v", err)
	}
	return addr
}

// grpcFrame wraps a message in gRPC framing: one compression byte plus a
// four-byte big-endian length.
func grpcFrame(msg []byte) []byte {
	out := make([]byte, 5, 5+len(msg))
	//nolint:gosec // test payloads are a few bytes
	binary.BigEndian.PutUint32(out[1:5], uint32(len(msg)))
	return append(out, msg...)
}

// payloadFor returns a valid response body for the RPC being called, so tests
// exercise a fully successful call rather than only the routing. ReadTip is the
// operation the routing tests drive; anything else gets an empty message.
func (r *versionRouter) payloadFor(path string) []byte {
	if strings.Contains(path, "SubmitTx") && r.submitRef != nil {
		var msg proto.Message = &submit.SubmitTxResponse{Ref: r.submitRef}
		switch {
		case strings.Contains(path, "utxorpc.v1alpha."):
			msg = &alphasubmit.SubmitTxResponse{Ref: r.submitRef}
		case strings.Contains(path, "utxorpc.v1beta."):
			msg = &betasubmit.SubmitTxResponse{Ref: r.submitRef}
		}
		encoded, err := proto.Marshal(msg)
		if err != nil {
			return nil
		}
		return encoded
	}
	if !strings.Contains(path, "ReadTip") {
		return nil
	}
	var (
		encoded []byte
		err     error
	)
	switch {
	case strings.Contains(path, "utxorpc.v1alpha."):
		encoded, err = proto.Marshal(&alphasync.ReadTipResponse{
			Tip: &alphasync.BlockRef{Slot: testTipSlot},
		})
	case strings.Contains(path, "utxorpc.v1beta."):
		encoded, err = proto.Marshal(&betasync.ReadTipResponse{
			Tip: &betasync.BlockRef{Slot: testTipSlot},
		})
	default:
		encoded, err = proto.Marshal(&syncpb.ReadTipResponse{
			Tip: &syncpb.BlockRef{Slot: testTipSlot},
		})
	}
	if err != nil {
		return nil
	}
	return encoded
}

// testTipSlot is the slot the recording server reports for ReadTip.
const testTipSlot = 4242

// versionRouter serves only the proto packages it is told to, answering
// everything else with gRPC UNIMPLEMENTED, which is how a server that exposes
// some versions but not others behaves.
type versionRouter struct {
	serve     string // proto package fragment to accept, e.g. "utxorpc.v1alpha."; "utxorpc." accepts all
	deny      string // proto package fragment to answer with PERMISSION_DENIED; "" denies none
	submitRef []byte

	mu    sync.Mutex
	paths []string
}

func TestSubmitTxVerifiesIDAcrossProtocolVersions(t *testing.T) {
	txCbor := []byte{0x84, 0xa0, 0xa0, 0xf5, 0xf6}
	want := common.Blake2b256Hash([]byte{0xa0})
	for _, version := range []string{"utxorpc.v1.", "utxorpc.v1beta.", "utxorpc.v1alpha."} {
		for _, mismatch := range []bool{false, true} {
			name := version + "matching"
			if mismatch {
				name = version + "mismatched"
			}
			t.Run(name, func(t *testing.T) {
				router, srv := newVersionRouter(t, version)
				router.submitRef = want.Bytes()
				if mismatch {
					router.submitRef = make([]byte, common.Blake2b256Size)
				}
				got, err := NewUtxoRpcChainContext(srv.URL, 1, nil).SubmitTxContext(t.Context(), txCbor)
				if mismatch {
					if err == nil || !strings.Contains(err.Error(), "transaction ID") {
						t.Fatalf("SubmitTxContext() error = %v, want transaction ID mismatch", err)
					}
					return
				}
				if err != nil || got != want {
					t.Fatalf("SubmitTxContext() = %x, %v, want %x, nil", got, err, want)
				}
			})
		}
	}
}

func (r *versionRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.mu.Unlock()

	// gRPC carries its status in trailers, not headers.
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
	if r.deny != "" && strings.Contains(req.URL.Path, r.deny) {
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Grpc-Status", "7") // PERMISSION_DENIED
		return
	}
	if !strings.Contains(req.URL.Path, r.serve) {
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Grpc-Status", "12") // UNIMPLEMENTED
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(grpcFrame(r.payloadFor(req.URL.Path)))
	w.Header().Set("Grpc-Status", "0")
}

func (r *versionRouter) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.paths))
	copy(out, r.paths)
	return out
}

func newVersionRouter(t *testing.T, serve string) (*versionRouter, *httptest.Server) {
	t.Helper()
	r := &versionRouter{serve: serve}
	srv := httptest.NewUnstartedServer(r)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	t.Cleanup(srv.Close)
	return r, srv
}

func TestProtocolParamsRejectsIncompleteFeeResponse(t *testing.T) {
	fee := &cardano.BigInt{BigInt: &cardano.BigInt_Int{Int: 44}}
	prices := &cardano.ExPrices{
		Memory: &cardano.RationalNumber{Numerator: 1, Denominator: 10},
		Steps:  &cardano.RationalNumber{Numerator: 1, Denominator: 10},
	}
	for _, tc := range []struct {
		name   string
		params *cardano.PParams
		valid  bool
	}{
		{name: "missing coefficient", params: &cardano.PParams{MinFeeConstant: fee, Prices: prices}},
		{name: "missing prices", params: &cardano.PParams{MinFeeCoefficient: fee, MinFeeConstant: fee}},
		{name: "complete", params: &cardano.PParams{MinFeeCoefficient: fee, MinFeeConstant: fee, Prices: prices}, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := proto.Marshal(&query.ReadParamsResponse{
				Values: &query.AnyChainParams{Params: &query.AnyChainParams_Cardano{Cardano: tc.params}},
			})
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(grpcFrame(payload))
				w.Header().Set("Grpc-Status", "0")
			}))
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)
			ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
			_, err = ctx.ProtocolParamsContext(t.Context())
			if (err == nil) != tc.valid {
				t.Fatalf("ProtocolParamsContext() error = %v; valid=%t", err, tc.valid)
			}
		})
	}
}

func TestUtxoByRefRejectsMismatchedResponseAcrossVersions(t *testing.T) {
	output := babbage.BabbageTransactionOutput{
		OutputAddress: versionTestAddress(t),
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 1_500_000},
	}
	nativeBytes, err := cbor.Encode(&output)
	if err != nil {
		t.Fatal(err)
	}
	var requested, returned common.Blake2b256
	requested[0] = 1
	returned[0] = 2
	for _, version := range []string{"utxorpc.v1.", "utxorpc.v1beta.", "utxorpc.v1alpha."} {
		t.Run(version, func(t *testing.T) {
			var payload []byte
			var err error
			switch version {
			case "utxorpc.v1alpha.":
				payload, err = proto.Marshal(&alphaquery.ReadUtxosResponse{Items: []*alphaquery.AnyUtxoData{{
					NativeBytes: nativeBytes, TxoRef: &alphaquery.TxoRef{Hash: returned.Bytes(), Index: 3},
				}}})
			case "utxorpc.v1beta.":
				payload, err = proto.Marshal(&betaquery.ReadUtxosResponse{Items: []*betaquery.AnyUtxoData{{
					NativeBytes: nativeBytes, TxoRef: &betaquery.TxoRef{Hash: returned.Bytes(), Index: 3},
				}}})
			default:
				payload, err = proto.Marshal(&query.ReadUtxosResponse{Items: []*query.AnyUtxoData{{
					NativeBytes: nativeBytes, TxoRef: &query.TxoRef{Hash: returned.Bytes(), Index: 3},
				}}})
			}
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(http.StatusOK)
				if !strings.Contains(req.URL.Path, version) {
					w.Header().Set("Grpc-Status", "12")
					return
				}
				_, _ = w.Write(grpcFrame(payload))
				w.Header().Set("Grpc-Status", "0")
			}))
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)
			ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
			if _, err := ctx.UtxoByRef(requested, 3); err == nil {
				t.Fatal("expected mismatched reference to be rejected")
			}
		})
	}
}

// TestFallsBackToV1BetaWhenV1Unimplemented covers the current Dolos and
// Dingo deployments, which serve v1beta and v1alpha but not v1: the v1
// attempt returns UNIMPLEMENTED and the call must succeed against v1beta.
func TestFallsBackToV1BetaWhenV1Unimplemented(t *testing.T) {
	router, srv := newVersionRouter(t, "utxorpc.v1beta.")
	cc := NewUtxoRpcChainContext(srv.URL, 1, nil)

	slot, err := cc.TipContext(t.Context())
	if err != nil {
		t.Fatalf("expected the v1beta fallback to answer, got: %v", err)
	}
	if slot != testTipSlot {
		t.Errorf("slot = %d, want %d from the v1beta server", slot, testTipSlot)
	}
	assertAttempts(t, router.recorded(), "utxorpc.v1.", "utxorpc.v1beta.")
	if got := cc.negotiatedVersion(); got != protoVersionV1Beta {
		t.Errorf("negotiated version = %s, want v1beta", got)
	}
}

// TestFallsBackToV1AlphaWhenNewerVersionsUnimplemented covers a deployment
// that serves only the oldest services: the v1 and v1beta attempts return
// UNIMPLEMENTED and the call must succeed against v1alpha.
func TestFallsBackToV1AlphaWhenNewerVersionsUnimplemented(t *testing.T) {
	router, srv := newVersionRouter(t, "utxorpc.v1alpha.")
	cc := NewUtxoRpcChainContext(srv.URL, 1, nil)

	slot, err := cc.TipContext(t.Context())
	if err != nil {
		t.Fatalf("expected the v1alpha fallback to answer, got: %v", err)
	}
	if slot != testTipSlot {
		t.Errorf("slot = %d, want %d from the v1alpha server", slot, testTipSlot)
	}
	assertAttempts(t, router.recorded(), "utxorpc.v1.", "utxorpc.v1beta.", "utxorpc.v1alpha.")
	if got := cc.negotiatedVersion(); got != protoVersionV1Alpha {
		t.Errorf("negotiated version = %s, want v1alpha", got)
	}
}

// assertAttempts checks that the recorded request paths went to the given
// proto packages, in order.
func assertAttempts(t *testing.T, paths []string, packages ...string) {
	t.Helper()
	if len(paths) != len(packages) {
		t.Fatalf("expected attempts on %v, got %v", packages, paths)
	}
	for i, pkg := range packages {
		if !strings.Contains(paths[i], "/"+pkg) {
			t.Errorf("attempt %d went to %s, want %s", i, paths[i], pkg)
		}
	}
}

// TestNegotiationIsStickyPerContext confirms the fallback probe happens once,
// not on every call.
func TestNegotiationIsStickyPerContext(t *testing.T) {
	router, srv := newVersionRouter(t, "utxorpc.v1alpha.")
	cc := NewUtxoRpcChainContext(srv.URL, 1, nil)

	for range 3 {
		if _, err := cc.TipContext(t.Context()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	for _, pkg := range []string{"utxorpc.v1.", "utxorpc.v1beta."} {
		var attempts int
		for _, p := range router.recorded() {
			if strings.Contains(p, "/"+pkg) {
				attempts++
			}
		}
		if attempts != 1 {
			t.Errorf(
				"%s was attempted %d times across 3 calls, want 1: %v",
				pkg, attempts, router.recorded(),
			)
		}
	}
}

// TestPrefersV1WhenAvailable confirms a server offering every version is used
// on v1, and that no older version is ever contacted.
func TestPrefersV1WhenAvailable(t *testing.T) {
	router, srv := newVersionRouter(t, "utxorpc.")
	cc := NewUtxoRpcChainContext(srv.URL, 1, nil)

	slot, err := cc.TipContext(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if slot != testTipSlot {
		t.Errorf("slot = %d, want %d", slot, testTipSlot)
	}
	assertAttempts(t, router.recorded(), "utxorpc.v1.")
	if got := cc.negotiatedVersion(); got != protoVersionV1 {
		t.Errorf("negotiated version = %s, want v1", got)
	}
}

// TestFallbackAppliesToEveryOperation makes sure every call site tries v1
// first and falls back through v1beta to v1alpha, so none was left wired
// directly to one version's client.
func TestFallbackAppliesToEveryOperation(t *testing.T) {
	addr := versionTestAddress(t)
	ops := map[string]func(*UtxoRpcChainContext) error{
		"ProtocolParams": func(c *UtxoRpcChainContext) error {
			_, err := c.ProtocolParamsContext(t.Context())
			return err
		},
		"Tip": func(c *UtxoRpcChainContext) error {
			_, err := c.TipContext(t.Context())
			return err
		},
		"Utxos": func(c *UtxoRpcChainContext) error {
			_, err := c.UtxosContext(t.Context(), addr)
			return err
		},
		"UtxoByRef": func(c *UtxoRpcChainContext) error {
			_, err := c.UtxoByRefContext(t.Context(), common.Blake2b256{}, 0)
			return err
		},
		"SubmitTx": func(c *UtxoRpcChainContext) error {
			_, err := c.SubmitTxContext(t.Context(), []byte{0x00})
			return err
		},
		"EvaluateTx": func(c *UtxoRpcChainContext) error {
			_, err := c.EvaluateTxContext(t.Context(), testTxCbor(t, false, common.RedeemerTagSpend), nil)
			return err
		},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			router, srv := newVersionRouter(t, "utxorpc.v1alpha.")
			cc := NewUtxoRpcChainContext(srv.URL, 1, nil)
			// Errors from parsing an empty response body are fine; what matters
			// is the order of the attempts.
			_ = op(cc)
			assertAttempts(t, router.recorded(), "utxorpc.v1.", "utxorpc.v1beta.", "utxorpc.v1alpha.")
		})
	}
}

// emptySearchUtxosResponse returns an empty SearchUtxos response of the given
// version's type.
func emptySearchUtxosResponse(version protoVersion) proto.Message {
	switch version {
	case protoVersionV1:
		return &query.SearchUtxosResponse{}
	case protoVersionV1Beta:
		return &betaquery.SearchUtxosResponse{}
	default:
		return &alphaquery.SearchUtxosResponse{}
	}
}

func TestUtxosRejectsOversizedResponseForEveryVersion(t *testing.T) {
	token := strings.Repeat("x", 16*1024*1024)
	for _, version := range []protoVersion{protoVersionV1, protoVersionV1Beta, protoVersionV1Alpha} {
		t.Run(version.String(), func(t *testing.T) {
			var payload []byte
			var err error
			switch version {
			case protoVersionV1:
				payload, err = proto.Marshal(&query.SearchUtxosResponse{NextToken: &token})
			case protoVersionV1Beta:
				payload, err = proto.Marshal(&betaquery.SearchUtxosResponse{NextToken: &token})
			default:
				payload, err = proto.Marshal(&alphaquery.SearchUtxosResponse{NextToken: token})
			}
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(grpcFrame(payload))
				w.Header().Set("Grpc-Status", "0")
			}))
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)

			ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
			ctx.rememberVersion(version)
			_, err = ctx.UtxosContext(t.Context(), versionTestAddress(t))
			if err == nil || !strings.Contains(err.Error(), "response exceeds") {
				t.Fatalf("UtxosContext() error = %v, want response limit", err)
			}
		})
	}
}

func TestUtxosRejectsCompressedOversizedResponseForEveryVersion(t *testing.T) {
	unknown := protowire.AppendTag(nil, 100, protowire.BytesType)
	unknown = protowire.AppendBytes(unknown, []byte(strings.Repeat("x", 17*1024*1024)))
	for _, version := range []protoVersion{protoVersionV1, protoVersionV1Beta, protoVersionV1Alpha} {
		t.Run(version.String(), func(t *testing.T) {
			message := emptySearchUtxosResponse(version)
			message.ProtoReflect().SetUnknown(unknown)
			payload, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			if _, err := writer.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			frame := grpcFrame(compressed.Bytes())
			frame[0] = 1
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Encoding", "gzip")
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(frame)
				w.Header().Set("Grpc-Status", "0")
			}))
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)

			ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
			ctx.rememberVersion(version)
			_, err = ctx.UtxosContext(t.Context(), versionTestAddress(t))
			if err == nil || !strings.Contains(err.Error(), "max") {
				t.Fatalf("UtxosContext() error = %v, want decompressed message limit", err)
			}
		})
	}
}

func TestUtxosAcceptsCompressedResponseForEveryVersion(t *testing.T) {
	for _, version := range []protoVersion{protoVersionV1, protoVersionV1Beta, protoVersionV1Alpha} {
		t.Run(version.String(), func(t *testing.T) {
			message := emptySearchUtxosResponse(version)
			payload, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			if _, err := writer.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			frame := grpcFrame(compressed.Bytes())
			frame[0] = 1
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Encoding", "gzip")
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(frame)
				w.Header().Set("Grpc-Status", "0")
			}))
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)

			ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
			ctx.rememberVersion(version)
			utxos, err := ctx.UtxosContext(t.Context(), versionTestAddress(t))
			if err != nil || len(utxos) != 0 {
				t.Fatalf("UtxosContext() = %d UTxOs, %v; want empty success", len(utxos), err)
			}
		})
	}
}

func TestUtxosRejectsDuplicateReferencesForEveryVersion(t *testing.T) {
	addr := versionTestAddress(t)
	output := babbage.BabbageTransactionOutput{
		OutputAddress: addr,
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 1_500_000},
	}
	nativeBytes, err := cbor.Encode(&output)
	if err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, common.Blake2b256Size)
	for _, version := range []protoVersion{protoVersionV1, protoVersionV1Beta, protoVersionV1Alpha} {
		t.Run(version.String(), func(t *testing.T) {
			var payload []byte
			var err error
			switch version {
			case protoVersionV1:
				item := &query.AnyUtxoData{NativeBytes: nativeBytes, TxoRef: &query.TxoRef{Hash: hash, Index: 3}}
				payload, err = proto.Marshal(&query.SearchUtxosResponse{Items: []*query.AnyUtxoData{item, item}})
			case protoVersionV1Beta:
				item := &betaquery.AnyUtxoData{NativeBytes: nativeBytes, TxoRef: &betaquery.TxoRef{Hash: hash, Index: 3}}
				payload, err = proto.Marshal(&betaquery.SearchUtxosResponse{Items: []*betaquery.AnyUtxoData{item, item}})
			default:
				item := &alphaquery.AnyUtxoData{NativeBytes: nativeBytes, TxoRef: &alphaquery.TxoRef{Hash: hash, Index: 3}}
				payload, err = proto.Marshal(&alphaquery.SearchUtxosResponse{Items: []*alphaquery.AnyUtxoData{item, item}})
			}
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(grpcFrame(payload))
				w.Header().Set("Grpc-Status", "0")
			}))
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)

			ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
			ctx.rememberVersion(version)
			if _, err := ctx.UtxosContext(t.Context(), addr); err == nil {
				t.Fatal("expected duplicate UTxO reference to fail")
			}
		})
	}
}

func TestUtxosReadsCompleteResultAcrossLargePages(t *testing.T) {
	unknown := protowire.AppendTag(nil, 100, protowire.BytesType)
	unknown = protowire.AppendBytes(unknown, []byte(strings.Repeat("x", 9*1024*1024)))
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestNum := requests.Add(1)
		token := strconv.Itoa(int(requestNum))
		resp := &query.SearchUtxosResponse{NextToken: &token}
		if requestNum <= 4 {
			resp.ProtoReflect().SetUnknown(unknown)
		} else {
			resp.NextToken = nil
		}
		payload, err := proto.Marshal(resp)
		if err != nil {
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(grpcFrame(payload))
		w.Header().Set("Grpc-Status", "0")
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	t.Cleanup(srv.Close)

	ctx := NewUtxoRpcChainContext(srv.URL, 1, nil)
	utxos, err := ctx.UtxosContext(t.Context(), versionTestAddress(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(utxos) != 0 {
		t.Fatalf("UTxOs = %d, want 0", len(utxos))
	}
	if got := requests.Load(); got != 5 {
		t.Fatalf("requests = %d, want 5 through the final page", got)
	}
}

// TestNonUnimplementedErrorsDoNotFallBack guards the fallback trigger. A
// transport or application error says nothing about which proto version a
// server speaks, so retrying it against another version would multiply the
// failure latency and hide the real cause.
func TestNonUnimplementedErrorsDoNotFallBack(t *testing.T) {
	rec := &versionRouter{serve: "\x00never matches"}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, req *http.Request) {
			rec.mu.Lock()
			rec.paths = append(rec.paths, req.URL.Path)
			rec.mu.Unlock()
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Grpc-Status", "7") // PERMISSION_DENIED
		},
	))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	cc := NewUtxoRpcChainContext(srv.URL, 1, nil)
	if _, err := cc.TipContext(t.Context()); err == nil {
		t.Fatal("expected the permission error to be returned")
	}

	assertAttempts(t, rec.recorded(), "utxorpc.v1.")
	if got := cc.negotiatedVersion(); got != protoVersionUnknown {
		t.Errorf(
			"negotiated version = %s after a transport-level failure, want unknown",
			got,
		)
	}
}

// TestFallbackStopsAtNonUnimplementedError covers a failure partway down the
// fallback chain: v1 is UNIMPLEMENTED, and v1beta fails for another reason. The
// v1beta error must be returned without trying v1alpha, which would answer, and
// the version must stay unnegotiated.
func TestFallbackStopsAtNonUnimplementedError(t *testing.T) {
	router, srv := newVersionRouter(t, "utxorpc.v1alpha.")
	router.deny = "utxorpc.v1beta."
	cc := NewUtxoRpcChainContext(srv.URL, 1, nil)

	_, err := cc.TipContext(t.Context())
	if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
		t.Fatalf("TipContext() error = %v (code %s), want the v1beta permission error", err, got)
	}
	assertAttempts(t, router.recorded(), "utxorpc.v1.", "utxorpc.v1beta.")
	if got := cc.negotiatedVersion(); got != protoVersionUnknown {
		t.Errorf("negotiated version = %s after a failed fallback, want unknown", got)
	}
}

// TestTranscodeRejectsUnrepresentableFields proves the runtime guard fires when
// an older message carries a field the v1 message cannot represent, rather
// than silently dropping it.
func TestTranscodeRejectsUnrepresentableFields(t *testing.T) {
	src := &alphasync.ReadTipResponse{}
	// Field 900 exists in neither schema, so it survives Marshal as an unknown
	// field and must be reported instead of discarded.
	src.ProtoReflect().SetUnknown(protoreflect.RawFields(
		[]byte{0xe0, 0x38, 0x01}, // field 900, varint, value 1
	))
	if err := transcode(src, &syncpb.ReadTipResponse{}); err == nil {
		t.Fatal("expected transcode to reject unrepresentable fields")
	} else if !strings.Contains(err.Error(), "diverged") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestTranscodePreservesValues checks the reprojection actually carries data
// across, not merely that it does not error.
func TestTranscodePreservesValues(t *testing.T) {
	src := &alphasync.ReadTipResponse{
		Tip: &alphasync.BlockRef{Slot: 12345, Height: 7},
	}
	dst := &syncpb.ReadTipResponse{}
	if err := transcode(src, dst); err != nil {
		t.Fatal(err)
	}
	if got := dst.GetTip().GetSlot(); got != 12345 {
		t.Errorf("slot = %d, want 12345", got)
	}
	if got := dst.GetTip().GetHeight(); got != 7 {
		t.Errorf("height = %d, want 7", got)
	}
}

// TestUtxoValueSchemasDifferBetweenVersions records how the parsed Cardano
// value structures differ, which is why UTxO responses are converted per
// version instead of reprojected.
//
// The difference is not a wire-type change: Asset field 2 is a BigInt message
// in both. v1alpha names it output_coin and adds mint_coin at field 3 for the
// minting case, while v1beta uses one quantity field for both; v1alpha also
// carries Multiasset.redeemer at field 3, which v1beta and v1 drop. Those
// extra v1alpha fields have no counterpart in the newer versions, so
// reprojecting a message that used them would move them into unknown fields.
func TestUtxoValueSchemasDifferBetweenVersions(t *testing.T) {
	alphaAsset := (&alphacardano.Asset{}).ProtoReflect().Descriptor()
	newAsset := (&cardano.Asset{}).ProtoReflect().Descriptor()

	alphaField2 := alphaAsset.Fields().ByNumber(2)
	newField2 := newAsset.Fields().ByNumber(2)
	if alphaField2 == nil || newField2 == nil {
		t.Fatal("expected both Asset messages to define field 2")
	}
	// Same wire type, different name: the quantity itself does carry across.
	if alphaField2.Kind() != newField2.Kind() {
		t.Errorf(
			"Asset field 2 kind changed: v1alpha %s, v1 %s",
			alphaField2.Kind(), newField2.Kind(),
		)
	}
	if alphaField2.Name() == newField2.Name() {
		t.Errorf(
			"Asset field 2 now has the same name in both versions (%s)",
			alphaField2.Name(),
		)
	}
	t.Logf(
		"Asset field 2: v1alpha %s, v1 %s, both %s",
		alphaField2.Name(), newField2.Name(), alphaField2.Kind(),
	)

	// Fields present only in v1alpha, which a reprojection could not represent.
	for _, only := range []struct {
		msg   protoreflect.MessageDescriptor
		newer protoreflect.MessageDescriptor
		field protoreflect.FieldNumber
	}{
		{alphaAsset, newAsset, 3},
		{
			(&alphacardano.Multiasset{}).ProtoReflect().Descriptor(),
			(&cardano.Multiasset{}).ProtoReflect().Descriptor(),
			3,
		},
	} {
		af := only.msg.Fields().ByNumber(only.field)
		if af == nil {
			t.Errorf("%s: expected field %d in v1alpha", only.msg.FullName(), only.field)
			continue
		}
		if only.newer.Fields().ByNumber(only.field) != nil {
			t.Errorf(
				"%s field %d (%s) now exists in v1 too; the schemas may have converged",
				only.msg.FullName(), only.field, af.Name(),
			)
			continue
		}
		t.Logf("%s field %d (%s) exists only in v1alpha", only.msg.FullName(), only.field, af.Name())
	}
}

// TestUtxoConversionSharedAcrossVersions confirms every version's converter
// produces the same UTxO from the same native bytes, which is the property
// that makes converting per version safe rather than duplicative.
func TestUtxoConversionSharedAcrossVersions(t *testing.T) {
	addr := versionTestAddress(t)
	output := babbage.BabbageTransactionOutput{
		OutputAddress: addr,
		OutputAmount:  mary.MaryTransactionOutputValue{Amount: 1_500_000},
	}
	nativeBytes, err := cbor.Encode(&output)
	if err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, common.Blake2b256Size)
	for i := range hash {
		hash[i] = 0x11
	}

	converted := map[string]func() (common.Utxo, error){
		"v1": func() (common.Utxo, error) {
			return utxoFromRpc(&query.AnyUtxoData{
				NativeBytes: nativeBytes,
				TxoRef:      &query.TxoRef{Hash: hash, Index: 3},
			})
		},
		"v1beta": func() (common.Utxo, error) {
			return utxoFromRpcBeta(&betaquery.AnyUtxoData{
				NativeBytes: nativeBytes,
				TxoRef:      &betaquery.TxoRef{Hash: hash, Index: 3},
			})
		},
		"v1alpha": func() (common.Utxo, error) {
			return utxoFromRpcAlpha(&alphaquery.AnyUtxoData{
				NativeBytes: nativeBytes,
				TxoRef:      &alphaquery.TxoRef{Hash: hash, Index: 3},
			})
		},
	}
	for version, convert := range converted {
		utxo, err := convert()
		if err != nil {
			t.Fatalf("%s conversion: %v", version, err)
		}
		if !bytes.Equal(utxo.Id.Id().Bytes(), hash) || utxo.Id.Index() != 3 {
			t.Errorf("%s reference = %x#%d, want %x#3", version, utxo.Id.Id(), utxo.Id.Index(), hash)
		}
		if got := utxo.Output.Amount().Uint64(); got != 1_500_000 {
			t.Errorf("%s amount = %d, want 1500000", version, got)
		}
	}
}

// TestProtoPackagesRemainWireCompatible is the guard behind the transcode
// approach: every message Apollo reprojects from v1beta or v1alpha onto v1 must
// assign the same field numbers, names and kinds in both proto packages. If a
// future codegen release diverges, this fails here rather than silently
// dropping data at runtime.
//
// Only the responses that are actually reprojected are listed. UTxO responses
// are deliberately absent because they are converted per version instead;
// TestUtxoValueSchemasDifferBetweenVersions records why.
func TestProtoPackagesRemainWireCompatible(t *testing.T) {
	pairs := []struct {
		name  string
		older proto.Message
		v1    proto.Message
	}{
		{"v1beta/ReadParamsResponse", &betaquery.ReadParamsResponse{}, &query.ReadParamsResponse{}},
		{"v1beta/ReadGenesisResponse", &betaquery.ReadGenesisResponse{}, &query.ReadGenesisResponse{}},
		{"v1beta/ReadEraSummaryResponse", &betaquery.ReadEraSummaryResponse{}, &query.ReadEraSummaryResponse{}},
		{"v1beta/ReadTipResponse", &betasync.ReadTipResponse{}, &syncpb.ReadTipResponse{}},
		{"v1beta/SubmitTxResponse", &betasubmit.SubmitTxResponse{}, &submit.SubmitTxResponse{}},
		{"v1beta/EvalTxResponse", &betasubmit.EvalTxResponse{}, &submit.EvalTxResponse{}},
		{"v1alpha/ReadParamsResponse", &alphaquery.ReadParamsResponse{}, &query.ReadParamsResponse{}},
		{"v1alpha/ReadGenesisResponse", &alphaquery.ReadGenesisResponse{}, &query.ReadGenesisResponse{}},
		{"v1alpha/ReadEraSummaryResponse", &alphaquery.ReadEraSummaryResponse{}, &query.ReadEraSummaryResponse{}},
		{"v1alpha/ReadTipResponse", &alphasync.ReadTipResponse{}, &syncpb.ReadTipResponse{}},
		{"v1alpha/SubmitTxResponse", &alphasubmit.SubmitTxResponse{}, &submit.SubmitTxResponse{}},
		{"v1alpha/EvalTxResponse", &alphasubmit.EvalTxResponse{}, &submit.EvalTxResponse{}},
	}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			assertFieldsCompatible(
				t,
				p.older.ProtoReflect().Descriptor(),
				p.v1.ProtoReflect().Descriptor(),
				map[string]struct{}{},
			)
		})
	}
}

// assertFieldsCompatible checks that every field of the older message exists
// in the newer message with the same number, name and kind. The newer version
// may add fields; it may not renumber, rename or retype existing ones.
//
// visited breaks cycles: protobuf messages may be recursive or mutually
// recursive, so descending unconditionally does not terminate.
func assertFieldsCompatible(
	t *testing.T,
	older, newer protoreflect.MessageDescriptor,
	visited map[string]struct{},
) {
	t.Helper()
	key := string(older.FullName()) + "|" + string(newer.FullName())
	if _, seen := visited[key]; seen {
		return
	}
	visited[key] = struct{}{}

	olderFields := older.Fields()
	newerFields := newer.Fields()
	for i := range olderFields.Len() {
		oldField := olderFields.Get(i)
		newField := newerFields.ByNumber(oldField.Number())
		if newField == nil {
			t.Errorf(
				"%s: field %s (number %d) is absent from the newer message",
				older.FullName(), oldField.Name(), oldField.Number(),
			)
			continue
		}
		if oldField.Name() != newField.Name() {
			t.Errorf(
				"%s: field number %d is %s in the older message but %s in the newer one",
				older.FullName(), oldField.Number(), oldField.Name(), newField.Name(),
			)
		}
		if oldField.Kind() != newField.Kind() {
			t.Errorf(
				"%s: field %s changed kind from %s to %s",
				older.FullName(), oldField.Name(), oldField.Kind(), newField.Kind(),
			)
		}
		if oldField.Cardinality() != newField.Cardinality() {
			t.Errorf(
				"%s: field %s changed cardinality from %s to %s",
				older.FullName(), oldField.Name(), oldField.Cardinality(), newField.Cardinality(),
			)
		}
		if oldField.Kind() == protoreflect.MessageKind && !oldField.IsMap() {
			assertFieldsCompatible(t, oldField.Message(), newField.Message(), visited)
		}
	}
}

// TestV1RequestsCarryConfiguredHeaders covers the v1 client, which Apollo
// builds itself rather than through go-sdk: hosted endpoints authenticate
// with a header such as an API key, so a v1 request without it would fail.
func TestV1RequestsCarryConfiguredHeaders(t *testing.T) {
	var (
		mu  sync.Mutex
		got []string
	)
	router := &versionRouter{serve: "utxorpc.v1."}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		got = append(got, req.Header.Get("dmtr-api-key"))
		mu.Unlock()
		router.ServeHTTP(w, req)
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	t.Cleanup(srv.Close)

	headers := map[string]string{"dmtr-api-key": "secret"}
	cc := NewUtxoRpcChainContext(srv.URL, 1, headers)
	// The context copies the headers, so a later change by the caller does
	// not alter requests already configured.
	headers["dmtr-api-key"] = "changed"
	if _, err := cc.TipContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertAttempts(t, router.recorded(), "utxorpc.v1.")
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "secret" {
		t.Fatalf("dmtr-api-key headers = %q, want [secret]", got)
	}
}
