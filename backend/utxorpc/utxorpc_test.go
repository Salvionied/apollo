package utxorpc

import (
	"errors"
	"math"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/plutigo/data"
	cardano "github.com/utxorpc/go-codegen/utxorpc/v1/cardano"
	submit "github.com/utxorpc/go-codegen/utxorpc/v1/submit"

	"github.com/Salvionied/apollo/v2/backend"
)

func TestUtxoRpcCapabilitiesAndUnsupportedOperations(t *testing.T) {
	ctx := NewUtxoRpcChainContext("http://localhost", 0, nil)
	if !backend.Supports(ctx, backend.CapabilityEvaluateTx|backend.CapabilityUtxoByRef|backend.CapabilityGenesisParams|backend.CapabilityCurrentEpoch) {
		t.Fatal("expected UTxO RPC supported capabilities")
	}
	if backend.Supports(ctx, backend.CapabilityEvaluateTxAdditionalUtxos) {
		t.Fatal("UTxO RPC reported unavailable capabilities")
	}

	tests := []struct {
		name       string
		capability backend.Capability
		call       func() error
	}{
		{"additional utxos", backend.CapabilityEvaluateTxAdditionalUtxos, func() error {
			_, err := ctx.EvaluateTx(nil, []common.Utxo{{}})
			return err
		}},
		{"script", backend.CapabilityScriptCbor, func() error { _, err := ctx.ScriptCbor(common.Blake2b224{}); return err }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.call()
			if !errors.Is(err, backend.ErrUnsupported) {
				t.Fatalf("expected ErrUnsupported, got %v", err)
			}
			var unsupported *backend.UnsupportedError
			if !errors.As(err, &unsupported) || unsupported.Capability != test.capability {
				t.Fatalf("unexpected unsupported error: %#v", err)
			}
		})
	}
}

func TestRequiredFeeInt64(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value *cardano.BigInt
		want  int64
		valid bool
	}{
		{name: "missing"},
		{name: "empty", value: &cardano.BigInt{}},
		{name: "zero", value: &cardano.BigInt{BigInt: &cardano.BigInt_Int{Int: 0}}},
		{name: "negative", value: &cardano.BigInt{BigInt: &cardano.BigInt_Int{Int: -1}}},
		{name: "overflow", value: &cardano.BigInt{BigInt: &cardano.BigInt_BigUInt{BigUInt: []byte{0x80, 0, 0, 0, 0, 0, 0, 0}}}},
		{name: "valid", value: &cardano.BigInt{BigInt: &cardano.BigInt_Int{Int: 44}}, want: 44, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := requiredFeeInt64(tc.value, "fee")
			if (err == nil) != tc.valid || (tc.valid && got != tc.want) {
				t.Fatalf("requiredFeeInt64() = %d, %v; want %d, valid=%t", got, err, tc.want, tc.valid)
			}
		})
	}
}

func TestRequiredExecutionPrices(t *testing.T) {
	valid := &cardano.ExPrices{
		Memory: &cardano.RationalNumber{Numerator: 577, Denominator: 10000},
		Steps:  &cardano.RationalNumber{Numerator: 721, Denominator: 10000000},
	}
	for _, tc := range []struct {
		name  string
		value *cardano.ExPrices
		valid bool
	}{
		{name: "missing"},
		{name: "empty", value: &cardano.ExPrices{}},
		{name: "zero denominator", value: &cardano.ExPrices{Memory: &cardano.RationalNumber{Numerator: 1}, Steps: valid.Steps}},
		{name: "zero numerator", value: &cardano.ExPrices{Memory: valid.Memory, Steps: &cardano.RationalNumber{Denominator: 1}}},
		{name: "valid", value: valid, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem, step, err := requiredExecutionPrices(tc.value)
			if (err == nil) != tc.valid || (tc.valid && (mem <= 0 || step <= 0)) {
				t.Fatalf("requiredExecutionPrices() = %v, %v, %v; valid=%t", mem, step, err, tc.valid)
			}
		})
	}
}

func evalTxResponse(errors []*cardano.EvalReport, redeemers []*cardano.Redeemer) *submit.EvalTxResponse {
	return &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{
					Errors:    errors,
					Redeemers: redeemers,
				},
			},
		},
	}
}

func TestSetReferenceScriptFeePricePreservesFraction(t *testing.T) {
	var pp backend.ProtocolParameters
	setReferenceScriptFeePrice(&pp, &cardano.RationalNumber{
		Numerator:   121,
		Denominator: 8,
	})

	if got, want := pp.RefScriptFeePerByteRational(), big.NewRat(121, 8); got.Cmp(want) != 0 {
		t.Fatalf("RefScriptFeePerByteRational() = %s, want %s", got, want)
	}
}

func TestSetReferenceScriptFeePricePreservesFullProtobufRange(t *testing.T) {
	const (
		maxNumerator   = int32(1<<31 - 1)
		maxDenominator = uint32(1<<32 - 1)
	)

	var pp backend.ProtocolParameters
	setReferenceScriptFeePrice(&pp, &cardano.RationalNumber{
		Numerator:   maxNumerator,
		Denominator: maxDenominator,
	})

	want := new(big.Rat).SetFrac(
		big.NewInt(int64(maxNumerator)),
		new(big.Int).SetUint64(uint64(maxDenominator)),
	)
	if got := pp.RefScriptFeePerByteRational(); got.Cmp(want) != 0 {
		t.Fatalf("RefScriptFeePerByteRational() = %s, want %s", got, want)
	}
}

func TestSetReferenceScriptFeePriceIgnoresZeroDenominator(t *testing.T) {
	initial := big.NewRat(121, 8)
	pp := backend.ProtocolParameters{
		MinFeeRefScriptCostPerByteRational: initial,
		MinFeeRefScriptCostPerByte:         15.125,
	}

	setReferenceScriptFeePrice(&pp, &cardano.RationalNumber{Numerator: 1})

	if got := pp.RefScriptFeePerByteRational(); got.Cmp(initial) != 0 {
		t.Fatalf("RefScriptFeePerByteRational() = %s, want %s", got, initial)
	}
}

func TestCostModelsFromRpcIncludesPlutusV4(t *testing.T) {
	models := costModelsFromRpc(&cardano.CostModels{
		PlutusV4: &cardano.CostModel{Values: []int64{1, 2, 3}},
	})
	got := models["PlutusV4"]
	if !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Fatalf("PlutusV4 cost model = %v, want [1 2 3]", got)
	}
}

func TestEvalTxResponseRejectsSingleEvaluationError(t *testing.T) {
	msg := evalTxResponse([]*cardano.EvalReport{
		{Msg: "PreservationOfValue"},
	}, nil)

	_, err := evalTxResponseToExUnits(msg)
	var evaluationErr *EvaluationError
	if !errors.As(err, &evaluationErr) {
		t.Fatalf("expected EvaluationError, got %v", err)
	}
	if !reflect.DeepEqual(evaluationErr.Messages, []string{"PreservationOfValue"}) {
		t.Fatalf("unexpected messages: %#v", evaluationErr.Messages)
	}
}

func TestEvalTxResponsePreservesMultipleEvaluationErrors(t *testing.T) {
	msg := evalTxResponse([]*cardano.EvalReport{
		{Msg: "  PreservationOfValue  "},
		{Msg: "ReqSignerMissing"},
		{Msg: " ScriptIntegrityHash "},
		{Msg: "Plutus phase-2 error"},
	}, nil)

	_, err := evalTxResponseToExUnits(msg)
	var evaluationErr *EvaluationError
	if !errors.As(err, &evaluationErr) {
		t.Fatalf("expected EvaluationError, got %v", err)
	}
	want := []string{
		"PreservationOfValue",
		"ReqSignerMissing",
		"ScriptIntegrityHash",
		"Plutus phase-2 error",
	}
	if !reflect.DeepEqual(evaluationErr.Messages, want) {
		t.Fatalf("unexpected messages: got %#v, want %#v", evaluationErr.Messages, want)
	}
}

func TestEvalTxResponseRejectsBlankEvaluationErrors(t *testing.T) {
	msg := evalTxResponse([]*cardano.EvalReport{
		nil,
		{Msg: " \t\n "},
	}, nil)

	_, err := evalTxResponseToExUnits(msg)
	var evaluationErr *EvaluationError
	if !errors.As(err, &evaluationErr) {
		t.Fatalf("expected EvaluationError, got %v", err)
	}
	if !reflect.DeepEqual(evaluationErr.Messages, []string{"script evaluation failed without an error message"}) {
		t.Fatalf("unexpected messages: %#v", evaluationErr.Messages)
	}
}

func TestEvalTxResponseRejectsErrorsWithRedeemers(t *testing.T) {
	msg := evalTxResponse(
		[]*cardano.EvalReport{{Msg: "Plutus phase-2 error"}},
		[]*cardano.Redeemer{{
			Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
			Index:   0,
			ExUnits: &cardano.ExUnits{Memory: 1700, Steps: 476468},
		}},
	)

	result, err := evalTxResponseToExUnits(msg)
	if result != nil {
		t.Fatalf("expected no partial result, got %#v", result)
	}
	var evaluationErr *EvaluationError
	if !errors.As(err, &evaluationErr) {
		t.Fatalf("expected EvaluationError, got %v", err)
	}
}

func TestEvalTxResponseToExpectedExUnitsPreservesEvaluationError(t *testing.T) {
	msg := evalTxResponse([]*cardano.EvalReport{
		{Msg: "ReqSignerMissing"},
	}, []*cardano.Redeemer{{
		Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
		Index:   0,
		ExUnits: &cardano.ExUnits{Memory: 1700, Steps: 476468},
	}})

	expected := map[common.RedeemerKey]struct{}{
		{Tag: common.RedeemerTagSpend, Index: 0}: {},
	}
	result, err := evalTxResponseToExpectedExUnits(msg, expected)
	if result != nil {
		t.Fatalf("expected no partial result, got %#v", result)
	}
	var evaluationErr *EvaluationError
	if !errors.As(err, &evaluationErr) {
		t.Fatalf("expected EvaluationError, got %v", err)
	}
	if !reflect.DeepEqual(evaluationErr.Messages, []string{"ReqSignerMissing"}) {
		t.Fatalf("unexpected messages: %#v", evaluationErr.Messages)
	}
}

func TestEvalTxResponseRejectsDuplicateRedeemerKey(t *testing.T) {
	msg := evalTxResponse(nil, []*cardano.Redeemer{
		{
			Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
			Index:   0,
			ExUnits: &cardano.ExUnits{Memory: 1700, Steps: 476468},
		},
		{
			Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
			Index:   0,
			ExUnits: &cardano.ExUnits{Memory: 250, Steps: 1000},
		},
	})

	if _, err := evalTxResponseToExUnits(msg); err == nil {
		t.Fatal("expected error for duplicate redeemer key")
	}
}

func TestEvalTxResponseToExUnitsRejectsNilResponse(t *testing.T) {
	if _, err := evalTxResponseToExUnits(nil); err == nil {
		t.Fatal("expected error for nil response")
	}
}

func TestEvalTxResponseToExUnitsRejectsMissingReport(t *testing.T) {
	if _, err := evalTxResponseToExUnits(&submit.EvalTxResponse{}); err == nil {
		t.Fatal("expected error for missing report")
	}
}

func TestEvalTxResponseToExUnitsRejectsMissingCardanoReport(t *testing.T) {
	msg := &submit.EvalTxResponse{Report: &submit.AnyChainEval{}}
	if _, err := evalTxResponseToExUnits(msg); err == nil {
		t.Fatal("expected error for missing cardano report")
	}
}

func TestEvalTxResponseToExUnitsRejectsZeroResults(t *testing.T) {
	msg := &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{},
			},
		},
	}
	if _, err := evalTxResponseToExUnits(msg); err == nil {
		t.Fatal("expected error for zero evaluation results")
	}
}

func TestEvalTxResponseToExUnitsRejectsMissingExUnits(t *testing.T) {
	msg := &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{
					Redeemers: []*cardano.Redeemer{
						{
							Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
							Index:   0,
						},
					},
				},
			},
		},
	}
	if _, err := evalTxResponseToExUnits(msg); err == nil {
		t.Fatal("expected error for redeemer without ExUnits")
	}
}

func TestEvalTxResponseToExUnitsConvertsRedeemers(t *testing.T) {
	msg := &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{
					Redeemers: []*cardano.Redeemer{
						{
							Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
							Index:   0,
							ExUnits: &cardano.ExUnits{Memory: 1700, Steps: 476468},
						},
						{
							Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_MINT,
							Index:   1,
							ExUnits: &cardano.ExUnits{Memory: 250, Steps: 1000},
						},
					},
				},
			},
		},
	}
	result, err := evalTxResponseToExpectedExUnits(msg, map[common.RedeemerKey]struct{}{
		{Tag: common.RedeemerTagSpend, Index: 0}: {},
		{Tag: common.RedeemerTagMint, Index: 1}:  {},
	})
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

func TestEvalTxResponseToExUnitsAcceptsZeroBasedSpend(t *testing.T) {
	msg := &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{
					Redeemers: []*cardano.Redeemer{
						{
							Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_UNSPECIFIED,
							Index:   0,
							ExUnits: &cardano.ExUnits{Memory: 1, Steps: 2},
						},
					},
				},
			},
		},
	}

	result, err := evalTxResponseToExpectedExUnits(msg, map[common.RedeemerKey]struct{}{
		{Tag: common.RedeemerTagSpend, Index: 0}: {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result[common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}]; !ok {
		t.Fatalf("expected zero-based purpose 0 to map to spend, got %#v", result)
	}
}

func TestEvalTxResponseToExUnitsAcceptsZeroBasedMint(t *testing.T) {
	msg := &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{
					Redeemers: []*cardano.Redeemer{
						{
							Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
							Index:   1,
							ExUnits: &cardano.ExUnits{Memory: 1, Steps: 2},
						},
					},
				},
			},
		},
	}

	result, err := evalTxResponseToExpectedExUnits(msg, map[common.RedeemerKey]struct{}{
		{Tag: common.RedeemerTagMint, Index: 1}: {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result[common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 1}]; !ok {
		t.Fatalf("expected zero-based purpose 1 to map to mint, got %#v", result)
	}
}

func TestEvalTxResponseToExpectedExUnitsStandardRedeemerPurposes(t *testing.T) {
	tests := []struct {
		name    string
		purpose cardano.RedeemerPurpose
		tag     common.RedeemerTag
	}{
		{"spend", cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, common.RedeemerTagSpend},
		{"mint", cardano.RedeemerPurpose_REDEEMER_PURPOSE_MINT, common.RedeemerTagMint},
		{"cert", cardano.RedeemerPurpose_REDEEMER_PURPOSE_CERT, common.RedeemerTagCert},
		{"reward", cardano.RedeemerPurpose_REDEEMER_PURPOSE_REWARD, common.RedeemerTagReward},
		{"vote", cardano.RedeemerPurpose_REDEEMER_PURPOSE_VOTE, common.RedeemerTagVoting},
		{"propose", cardano.RedeemerPurpose_REDEEMER_PURPOSE_PROPOSE, common.RedeemerTagProposing},
		{"guarding", cardano.RedeemerPurpose_REDEEMER_PURPOSE_GUARDING, common.RedeemerTagGuarding},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expected := redeemerKeys(common.RedeemerKey{Tag: tc.tag, Index: 2})
			result, err := evalTxResponseToExpectedExUnits(evalResponse(redeemer(tc.purpose, 2)), expected)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := result[common.RedeemerKey{Tag: tc.tag, Index: 2}]; !ok {
				t.Fatalf("expected %v key, got %#v", tc.tag, result)
			}
		})
	}
}

// TestEvalTxResponseToExpectedExUnitsZeroBasedGuarding covers a server that
// numbers purposes from zero: its guarding redeemer arrives as purpose 6,
// which the standard numbering calls PROPOSE.
func TestEvalTxResponseToExpectedExUnitsZeroBasedGuarding(t *testing.T) {
	key := common.RedeemerKey{Tag: common.RedeemerTagGuarding, Index: 0}
	result, err := evalTxResponseToExpectedExUnits(
		evalResponse(redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_PROPOSE, 0)),
		redeemerKeys(key),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result[key]; !ok || len(result) != 1 {
		t.Fatalf("expected only %v, got %#v", key, result)
	}
}

func TestEvalTxResponseToExpectedExUnitsMixedPurposeEncodings(t *testing.T) {
	tests := []struct {
		name      string
		redeemers []*cardano.Redeemer
		expected  map[common.RedeemerKey]struct{}
	}{
		{
			name: "standard",
			redeemers: []*cardano.Redeemer{
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 0),
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_MINT, 1),
			},
			expected: redeemerKeys(
				common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0},
				common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 1},
			),
		},
		{
			name: "zero-based",
			redeemers: []*cardano.Redeemer{
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_UNSPECIFIED, 0),
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 1),
			},
			expected: redeemerKeys(
				common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0},
				common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 1},
			),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := evalTxResponseToExpectedExUnits(evalResponse(tc.redeemers...), tc.expected)
			if err != nil {
				t.Fatal(err)
			}
			if !sameRedeemerKeySet(result, tc.expected) {
				t.Fatalf("expected keys %s, got %s", formatRedeemerKeys(tc.expected), formatRedeemerKeys(redeemerKeySet(result)))
			}
		})
	}
}

func TestEvalTxResponseToExpectedExUnitsUsesFallbackForMintReportedAsSpend(t *testing.T) {
	expected := redeemerKeys(common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 7})
	result, err := evalTxResponseToExpectedExUnits(
		evalResponse(redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 7)),
		expected,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result[common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 7}]; !ok {
		t.Fatalf("expected mint key, got %#v", result)
	}
}

func TestEvalTxResponseToExpectedExUnitsRejectsMismatchedRedeemerKeys(t *testing.T) {
	tests := []struct {
		name      string
		redeemers []*cardano.Redeemer
		expected  map[common.RedeemerKey]struct{}
	}{
		{
			name:      "partial",
			redeemers: []*cardano.Redeemer{redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 0)},
			expected: redeemerKeys(
				common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0},
				common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 1},
			),
		},
		{
			name: "extra",
			redeemers: []*cardano.Redeemer{
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 0),
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_MINT, 1),
			},
			expected: redeemerKeys(common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}),
		},
		{
			name: "duplicate",
			redeemers: []*cardano.Redeemer{
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 0),
				redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 0),
			},
			expected: redeemerKeys(common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}),
		},
		{
			name:      "unknown purpose",
			redeemers: []*cardano.Redeemer{redeemer(cardano.RedeemerPurpose(99), 0)},
			expected:  redeemerKeys(common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0}),
		},
		{
			name:      "transaction has no redeemers",
			redeemers: []*cardano.Redeemer{redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND, 0)},
			expected:  redeemerKeys(),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := evalTxResponseToExpectedExUnits(evalResponse(tc.redeemers...), tc.expected); err == nil {
				t.Fatal("expected redeemer key mismatch error")
			}
		})
	}
}

func TestEvalTxResponseToExpectedExUnitsFormatsKeysDeterministically(t *testing.T) {
	expected := redeemerKeys(
		common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 2},
		common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 1},
	)
	_, err := evalTxResponseToExpectedExUnits(
		evalResponse(redeemer(cardano.RedeemerPurpose_REDEEMER_PURPOSE_REWARD, 9)),
		expected,
	)
	if err == nil {
		t.Fatal("expected redeemer key mismatch error")
	}
	if got, want := err.Error(), "expected keys [0:1, 1:2]"; !strings.Contains(got, want) {
		t.Fatalf("expected deterministic key order %q, got %q", want, got)
	}
}

func TestExpectedRedeemerKeys(t *testing.T) {
	expected := redeemerKeys(
		common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 1},
		common.RedeemerKey{Tag: common.RedeemerTagVoting, Index: 2},
	)
	tx := conway.ConwayTransaction{
		WitnessSet: conway.ConwayTransactionWitnessSet{
			WsRedeemers: conway.ConwayRedeemers{
				Redeemers: map[common.RedeemerKey]common.RedeemerValue{
					{Tag: common.RedeemerTagSpend, Index: 1}:  testRedeemerValue(),
					{Tag: common.RedeemerTagVoting, Index: 2}: testRedeemerValue(),
				},
			},
		},
		TxIsValid: true,
	}
	txCbor, err := cbor.Encode(tx)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := expectedRedeemerKeys(txCbor)
	if err != nil {
		t.Fatal(err)
	}
	if !sameRedeemerKeySet(actual, expected) {
		t.Fatalf("expected keys %s, got %s", formatRedeemerKeys(expected), formatRedeemerKeys(actual))
	}
}

func TestExpectedRedeemerKeysRejectsMalformedCbor(t *testing.T) {
	if _, err := expectedRedeemerKeys([]byte{0xff}); err == nil {
		t.Fatal("expected malformed transaction CBOR error")
	}
}

func TestEvaluateTxRejectsMalformedTransactionBeforeRequest(t *testing.T) {
	ctx := &UtxoRpcChainContext{}
	if _, err := ctx.EvaluateTx([]byte{0xff}, nil); err == nil {
		t.Fatal("expected malformed transaction CBOR error")
	}
}

func TestEvalTxResponseToExpectedExUnitsRejectsInvalidExUnits(t *testing.T) {
	tests := []struct {
		name     string
		redeemer *cardano.Redeemer
	}{
		{
			name: "missing",
			redeemer: &cardano.Redeemer{
				Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
				Index:   0,
			},
		},
		{
			name: "overflow",
			redeemer: &cardano.Redeemer{
				Purpose: cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND,
				Index:   0,
				ExUnits: &cardano.ExUnits{Memory: ^uint64(0), Steps: ^uint64(0)},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expected := redeemerKeys(common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: 0})
			if _, err := evalTxResponseToExpectedExUnits(evalResponse(tc.redeemer), expected); err == nil {
				t.Fatal("expected invalid ExUnits error")
			}
		})
	}
}

func redeemerKeys(keys ...common.RedeemerKey) map[common.RedeemerKey]struct{} {
	result := make(map[common.RedeemerKey]struct{}, len(keys))
	for _, key := range keys {
		result[key] = struct{}{}
	}
	return result
}

func redeemer(purpose cardano.RedeemerPurpose, index uint32) *cardano.Redeemer {
	return &cardano.Redeemer{
		Purpose: purpose,
		Index:   index,
		ExUnits: &cardano.ExUnits{Memory: 1, Steps: 2},
	}
}

func evalResponse(redeemers ...*cardano.Redeemer) *submit.EvalTxResponse {
	return &submit.EvalTxResponse{
		Report: &submit.AnyChainEval{
			Chain: &submit.AnyChainEval_Cardano{
				Cardano: &cardano.TxEval{Redeemers: redeemers},
			},
		},
	}
}

func testRedeemerValue() common.RedeemerValue {
	return common.RedeemerValue{
		Data:    common.Datum{Data: data.NewInteger(big.NewInt(0))},
		ExUnits: common.ExUnits{Memory: 1, Steps: 1},
	}
}

func TestSetProtocolVersion(t *testing.T) {
	var pp backend.ProtocolParameters
	if err := setProtocolVersion(&pp, &cardano.ProtocolVersion{Major: 12, Minor: 1}); err != nil {
		t.Fatal(err)
	}
	if pp.ProtocolMajorVersion != 12 || pp.ProtocolMinorVersion != 1 {
		t.Fatalf("protocol version = %d.%d, want 12.1", pp.ProtocolMajorVersion, pp.ProtocolMinorVersion)
	}
	if err := setProtocolVersion(&pp, nil); err != nil {
		t.Fatal(err)
	}
	if pp.ProtocolMajorVersion != 12 {
		t.Fatal("a missing protocol version must leave the parameters unchanged")
	}
}

func TestSetProtocolVersionRejectsOutOfRange(t *testing.T) {
	var pp backend.ProtocolParameters
	if err := setProtocolVersion(&pp, &cardano.ProtocolVersion{Major: math.MaxUint32}); err == nil {
		t.Fatal("expected an error for an out-of-range major version")
	}
}
