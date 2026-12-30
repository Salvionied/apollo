package utxorpc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/gouroboros/ledger/dijkstra"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	cardano "github.com/utxorpc/go-codegen/utxorpc/v1/cardano"
	query "github.com/utxorpc/go-codegen/utxorpc/v1/query"
	submit "github.com/utxorpc/go-codegen/utxorpc/v1/submit"
	syncpb "github.com/utxorpc/go-codegen/utxorpc/v1/sync"
	alphacardano "github.com/utxorpc/go-codegen/utxorpc/v1alpha/cardano"
	alphaquery "github.com/utxorpc/go-codegen/utxorpc/v1alpha/query"
	alphaqueryconnect "github.com/utxorpc/go-codegen/utxorpc/v1alpha/query/queryconnect"
	alphasubmit "github.com/utxorpc/go-codegen/utxorpc/v1alpha/submit"
	alphasubmitconnect "github.com/utxorpc/go-codegen/utxorpc/v1alpha/submit/submitconnect"
	alphasync "github.com/utxorpc/go-codegen/utxorpc/v1alpha/sync"
	alphasyncconnect "github.com/utxorpc/go-codegen/utxorpc/v1alpha/sync/syncconnect"
	alphawatchconnect "github.com/utxorpc/go-codegen/utxorpc/v1alpha/watch/watchconnect"
	betacardano "github.com/utxorpc/go-codegen/utxorpc/v1beta/cardano"
	betaquery "github.com/utxorpc/go-codegen/utxorpc/v1beta/query"
	betasubmit "github.com/utxorpc/go-codegen/utxorpc/v1beta/submit"
	betasync "github.com/utxorpc/go-codegen/utxorpc/v1beta/sync"
	sdk "github.com/utxorpc/go-sdk"
	alphasdk "github.com/utxorpc/go-sdk/v1alpha"

	"github.com/Salvionied/apollo/v2/backend"
	"github.com/Salvionied/apollo/v2/internal/backendutil"
)

// UtxoRpcChainContext implements backend.ChainContext using the UTxO RPC protocol.
//
// Requests are made against utxorpc.v1, the only version that carries the
// Dijkstra fields. If a server reports that service unimplemented, the context
// falls back to utxorpc.v1beta and then utxorpc.v1alpha and remembers the
// version that answered, so servers that expose only the older services keep
// working without any configuration.
type UtxoRpcChainContext struct {
	v1Client    *v1Client
	betaClient  *sdk.UtxorpcClient
	alphaClient *alphasdk.UtxorpcClient
	networkId   uint8

	versionMu sync.Mutex
	version   protoVersion

	cacheMu        sync.Mutex
	cachedParams   *backend.ProtocolParameters
	cachedGenesis  *backend.GenesisParameters
	cachedEras     []*cardano.EraSummary
	paramsCacheAt  time.Time
	genesisCacheAt time.Time
	eraCacheAt     time.Time
}

// cacheExpiry is how long protocol and genesis parameters are reused before
// the server is asked again. The transaction builder reads them many times per
// transaction.
const cacheExpiry = 5 * time.Minute

var _ backend.ContextChainContext = (*UtxoRpcChainContext)(nil)

// Capabilities reports the UTxO RPC operations supported by this client.
func (u *UtxoRpcChainContext) Capabilities() backend.CapabilitySet {
	return backend.CapabilitySet(backend.AllCapabilities) &^
		backend.CapabilitySet(backend.CapabilityEvaluateTxAdditionalUtxos|backend.CapabilityScriptCbor)
}

// EvaluationError reports deterministic Cardano transaction-evaluation errors
// returned by the UTxO RPC provider.
type EvaluationError struct {
	Messages []string
}

func (e *EvaluationError) Error() string {
	return strings.Join(e.Messages, "; ")
}

// NewUtxoRpcChainContext creates a new UTxO RPC chain context.
//
// The headers are copied, so changing the map afterwards does not alter the
// requests.
func NewUtxoRpcChainContext(baseUrl string, networkId uint8, headers map[string]string) *UtxoRpcChainContext {
	headers = maps.Clone(headers)
	opts := []sdk.ClientOption{
		sdk.WithBaseUrl(baseUrl),
		sdk.WithConnectOptions(connect.WithReadMaxBytes(maxRpcResponseBytes)),
	}
	if len(headers) > 0 {
		opts = append(opts, sdk.WithHeaders(headers))
	}
	baseClient := sdk.NewClient(opts...)
	opts = append(opts, sdk.WithHttpClient(&boundedResponseClient{client: baseClient.HTTPClient()}))
	betaClient := sdk.NewClient(opts...)
	// Every version's client is built up front because no constructor
	// performs network I/O; only the one that ends up negotiated is used.
	alphaOpts := []alphasdk.ClientOption{
		alphasdk.WithBaseUrl(baseUrl),
	}
	if len(headers) > 0 {
		alphaOpts = append(alphaOpts, alphasdk.WithHeaders(headers))
	}
	baseAlphaClient := alphasdk.NewClient(alphaOpts...)
	alphaOpts = append(alphaOpts, alphasdk.WithHttpClient(&boundedResponseClient{client: baseAlphaClient.HTTPClient()}))
	alphaClient := alphasdk.NewClient(alphaOpts...)
	alphaConnectOpts := []connect.ClientOption{connect.WithGRPC(), connect.WithReadMaxBytes(maxRpcResponseBytes)}
	alphaClient.Query = alphaqueryconnect.NewQueryServiceClient(alphaClient.HTTPClient(), baseUrl, alphaConnectOpts...)
	alphaClient.Submit = alphasubmitconnect.NewSubmitServiceClient(alphaClient.HTTPClient(), baseUrl, alphaConnectOpts...)
	alphaClient.Sync = alphasyncconnect.NewSyncServiceClient(alphaClient.HTTPClient(), baseUrl, alphaConnectOpts...)
	alphaClient.Watch = alphawatchconnect.NewWatchServiceClient(alphaClient.HTTPClient(), baseUrl, alphaConnectOpts...)
	return &UtxoRpcChainContext{
		v1Client:    newV1Client(betaClient.HTTPClient(), baseUrl, headers),
		betaClient:  betaClient,
		alphaClient: alphaClient,
		networkId:   networkId,
	}
}

const (
	maxRpcResponseBytes = 16 * 1024 * 1024
	maxRpcPageItems     = 1000
)

type boundedResponseClient struct {
	client connect.HTTPClient
}

func (c *boundedResponseClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if resp.ContentLength > maxRpcResponseBytes {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("UTxO RPC response exceeds %d bytes", maxRpcResponseBytes)
	}
	resp.Body = &boundedResponseBody{ReadCloser: resp.Body, remaining: maxRpcResponseBytes + 1}
	return resp, nil
}

type boundedResponseBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedResponseBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining == 0 {
		return 0, fmt.Errorf("UTxO RPC response exceeds %d bytes", maxRpcResponseBytes)
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining == 0 {
		return n, fmt.Errorf("UTxO RPC response exceeds %d bytes", maxRpcResponseBytes)
	}
	return n, err
}

func requiredFeeInt64(bi *cardano.BigInt, field string) (int64, error) {
	if bi == nil {
		return 0, fmt.Errorf("missing %s", field)
	}
	oneof := bi.GetBigInt()
	if oneof == nil {
		return 0, fmt.Errorf("missing %s", field)
	}
	var value int64
	switch v := oneof.(type) {
	case *cardano.BigInt_Int:
		if v == nil {
			return 0, fmt.Errorf("missing %s", field)
		}
		value = v.Int
	case *cardano.BigInt_BigUInt:
		if v == nil {
			return 0, fmt.Errorf("missing %s", field)
		}
		n := new(big.Int).SetBytes(v.BigUInt)
		if !n.IsInt64() {
			return 0, fmt.Errorf("%s exceeds int64 range", field)
		}
		value = n.Int64()
	case *cardano.BigInt_BigNInt:
		return 0, fmt.Errorf("invalid negative %s", field)
	default:
		return 0, fmt.Errorf("missing %s", field)
	}
	if value <= 0 {
		return 0, fmt.Errorf("invalid %s", field)
	}
	return value, nil
}

func bigIntToString(bi *cardano.BigInt) string {
	if bi == nil {
		return "0"
	}
	oneof := bi.GetBigInt()
	if oneof == nil {
		return "0"
	}
	switch v := oneof.(type) {
	case *cardano.BigInt_Int:
		if v == nil {
			return "0"
		}
		return strconv.FormatInt(v.Int, 10)
	case *cardano.BigInt_BigUInt:
		if v == nil {
			return "0"
		}
		return new(big.Int).SetBytes(v.BigUInt).String()
	case *cardano.BigInt_BigNInt:
		if v == nil {
			return "0"
		}
		n := new(big.Int).SetBytes(v.BigNInt)
		n.Neg(n)
		return n.String()
	default:
		return "0"
	}
}

func (u *UtxoRpcChainContext) ProtocolParams() (backend.ProtocolParameters, error) {
	return u.ProtocolParamsContext(context.Background())
}

func (u *UtxoRpcChainContext) ProtocolParamsContext(ctx context.Context) (backend.ProtocolParameters, error) {
	u.cacheMu.Lock()
	if u.cachedParams != nil && time.Since(u.paramsCacheAt) < cacheExpiry {
		pp := backendutil.CloneProtocolParams(*u.cachedParams)
		u.cacheMu.Unlock()
		return pp, nil
	}
	u.cacheMu.Unlock()

	pp, err := u.fetchProtocolParams(ctx)
	if err != nil {
		return backend.ProtocolParameters{}, err
	}

	cached := backendutil.CloneProtocolParams(pp)
	u.cacheMu.Lock()
	u.cachedParams = &cached
	u.paramsCacheAt = time.Now()
	u.cacheMu.Unlock()
	return pp, nil
}

func (u *UtxoRpcChainContext) fetchProtocolParams(ctx context.Context) (backend.ProtocolParameters, error) {
	msg, err := callWithVersionFallback(ctx, u,
		versionCalls[*query.ReadParamsResponse]{
			v1: func(ctx context.Context) (*query.ReadParamsResponse, error) {
				req := connect.NewRequest(&query.ReadParamsRequest{})
				u.v1Client.addHeaders(req)
				resp, err := u.v1Client.query.ReadParams(ctx, req)
				if err != nil {
					return nil, err
				}
				return resp.Msg, nil
			},
			beta: func(ctx context.Context) (*query.ReadParamsResponse, error) {
				req := connect.NewRequest(&betaquery.ReadParamsRequest{})
				u.betaClient.AddHeadersToRequest(req)
				resp, err := u.betaClient.ReadParamsWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &query.ReadParamsResponse{})
			},
			alpha: func(ctx context.Context) (*query.ReadParamsResponse, error) {
				req := connect.NewRequest(&alphaquery.ReadParamsRequest{})
				u.alphaClient.AddHeadersToRequest(req)
				resp, err := u.alphaClient.ReadParamsWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &query.ReadParamsResponse{})
			},
		},
	)
	if err != nil {
		return backend.ProtocolParameters{}, err
	}

	params := msg.GetValues().GetCardano()
	if params == nil {
		return backend.ProtocolParameters{}, errors.New("no cardano params in response")
	}

	maxBlockSize, err := backendutil.BoundedIntFromUint64(params.GetMaxBlockBodySize(), "max block body size")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	maxTxSize, err := backendutil.BoundedIntFromUint64(params.GetMaxTxSize(), "max tx size")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	maxBlockHeaderSize, err := backendutil.BoundedIntFromUint64(params.GetMaxBlockHeaderSize(), "max block header size")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	collateralPercent, err := backendutil.BoundedIntFromUint64(params.GetCollateralPercentage(), "collateral percentage")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	maxCollateralInputs, err := backendutil.BoundedIntFromUint64(params.GetMaxCollateralInputs(), "max collateral inputs")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}

	minFeeCoefficient, err := requiredFeeInt64(params.GetMinFeeCoefficient(), "min fee coefficient")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	minFeeConstant, err := requiredFeeInt64(params.GetMinFeeConstant(), "min fee constant")
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	pp := backend.ProtocolParameters{
		MinFeeCoefficient:   minFeeCoefficient,
		MinFeeConstant:      minFeeConstant,
		MaxBlockSize:        maxBlockSize,
		MaxTxSize:           maxTxSize,
		MaxBlockHeaderSize:  maxBlockHeaderSize,
		CoinsPerUtxoByte:    bigIntToString(params.GetCoinsPerUtxoByte()),
		MaxValSize:          strconv.FormatUint(params.GetMaxValueSize(), 10),
		CollateralPercent:   collateralPercent,
		MaxCollateralInputs: maxCollateralInputs,
		KeyDeposits:         bigIntToString(params.GetStakeKeyDeposit()),
		PoolDeposits:        bigIntToString(params.GetPoolDeposit()),
	}

	if txEx := params.GetMaxExecutionUnitsPerTransaction(); txEx != nil {
		pp.MaxTxExMem = strconv.FormatUint(txEx.GetMemory(), 10)
		pp.MaxTxExSteps = strconv.FormatUint(txEx.GetSteps(), 10)
	}
	if blockEx := params.GetMaxExecutionUnitsPerBlock(); blockEx != nil {
		pp.MaxBlockExMem = strconv.FormatUint(blockEx.GetMemory(), 10)
		pp.MaxBlockExSteps = strconv.FormatUint(blockEx.GetSteps(), 10)
	}

	priceMem, priceStep, err := requiredExecutionPrices(params.GetPrices())
	if err != nil {
		return backend.ProtocolParameters{}, err
	}
	pp.PriceMem = priceMem
	pp.PriceStep = priceStep
	pp.PriceMemRational = big.NewRat(int64(params.GetPrices().GetMemory().GetNumerator()), int64(params.GetPrices().GetMemory().GetDenominator()))
	pp.PriceStepRational = big.NewRat(int64(params.GetPrices().GetSteps().GetNumerator()), int64(params.GetPrices().GetSteps().GetDenominator()))

	if err := setProtocolVersion(&pp, params.GetProtocolVersion()); err != nil {
		return backend.ProtocolParameters{}, err
	}

	// Conway reference-script base price (lovelace per byte for the first tier),
	// exposed as a rational number.
	setReferenceScriptFeePrice(&pp, params.GetMinFeeScriptRefCostPerByte())
	if err := setReferenceScriptLimits(&pp, params); err != nil {
		return backend.ProtocolParameters{}, err
	}

	pp.CostModels = costModelsFromRpc(params.GetCostModels())

	return pp, nil
}

func requiredExecutionPrices(prices *cardano.ExPrices) (float64, float64, error) {
	if prices == nil || prices.GetMemory() == nil || prices.GetMemory().GetNumerator() <= 0 || prices.GetMemory().GetDenominator() == 0 ||
		prices.GetSteps() == nil || prices.GetSteps().GetNumerator() <= 0 || prices.GetSteps().GetDenominator() == 0 {
		return 0, 0, errors.New("missing or invalid execution prices")
	}
	return float64(prices.GetMemory().GetNumerator()) / float64(prices.GetMemory().GetDenominator()),
		float64(prices.GetSteps().GetNumerator()) / float64(prices.GetSteps().GetDenominator()), nil
}

// setProtocolVersion copies the chain's protocol version, which gates
// era-specific transaction formats such as Dijkstra.
func setProtocolVersion(pp *backend.ProtocolParameters, version *cardano.ProtocolVersion) error {
	if version == nil {
		return nil
	}
	major, err := backendutil.BoundedIntFromUint64(uint64(version.GetMajor()), "protocol major version")
	if err != nil {
		return err
	}
	minor, err := backendutil.BoundedIntFromUint64(uint64(version.GetMinor()), "protocol minor version")
	if err != nil {
		return err
	}
	pp.ProtocolMajorVersion = major
	pp.ProtocolMinorVersion = minor
	return nil
}

func setReferenceScriptFeePrice(pp *backend.ProtocolParameters, price *cardano.RationalNumber) {
	if price == nil || price.GetDenominator() == 0 {
		return
	}
	rational := new(big.Rat).SetFrac(
		big.NewInt(int64(price.GetNumerator())),
		new(big.Int).SetUint64(uint64(price.GetDenominator())),
	)
	pp.MinFeeRefScriptCostPerByteRational = rational
	pp.MinFeeRefScriptCostPerByte, _ = rational.Float64()
}

// setReferenceScriptLimits copies the Dijkstra reference-script tier stride
// and multiplier and the per-transaction size limit, which only utxorpc.v1
// reports. A Conway-era server leaves them unset, and Apollo keeps Conway's
// fixed tiers. The stride and multiplier are used only as a pair, so a server
// that reports one without the other is rejected rather than half-applied.
func setReferenceScriptLimits(pp *backend.ProtocolParameters, params *cardano.PParams) error {
	if params.MaxRefScriptSizePerTx != nil {
		size, err := backendutil.BoundedIntFromUint64(params.GetMaxRefScriptSizePerTx(), "max reference script size per tx")
		if err != nil {
			return err
		}
		pp.MaximumReferenceScriptsSize = size
	}
	stride, multiplier := params.RefScriptCostStride, params.GetRefScriptCostMultiplier()
	if stride == nil && multiplier == nil {
		return nil
	}
	if stride == nil || multiplier == nil {
		return errors.New("reference script cost stride and multiplier must be reported together")
	}
	if *stride == 0 {
		return errors.New("invalid reference script cost stride 0")
	}
	strideInt, err := backendutil.BoundedIntFromUint64(*stride, "reference script cost stride")
	if err != nil {
		return err
	}
	if multiplier.GetNumerator() <= 0 || multiplier.GetDenominator() == 0 {
		return fmt.Errorf(
			"invalid reference script cost multiplier %d/%d",
			multiplier.GetNumerator(), multiplier.GetDenominator(),
		)
	}
	pp.MinFeeReferenceScriptsRange = strideInt
	pp.MinFeeReferenceScriptsMultiplierRational = new(big.Rat).SetFrac(
		big.NewInt(int64(multiplier.GetNumerator())),
		new(big.Int).SetUint64(uint64(multiplier.GetDenominator())),
	)
	return nil
}

// costModelsFromRpc translates UTxO RPC cost models to the canonical names
// expected by ComputeScriptDataHash.
func costModelsFromRpc(cm *cardano.CostModels) map[string][]int64 {
	if cm == nil {
		return nil
	}
	models := make(map[string][]int64)
	if v1 := cm.GetPlutusV1(); v1 != nil {
		models["PlutusV1"] = append([]int64(nil), v1.GetValues()...)
	}
	if v2 := cm.GetPlutusV2(); v2 != nil {
		models["PlutusV2"] = append([]int64(nil), v2.GetValues()...)
	}
	if v3 := cm.GetPlutusV3(); v3 != nil {
		models["PlutusV3"] = append([]int64(nil), v3.GetValues()...)
	}
	if v4 := cm.GetPlutusV4(); v4 != nil {
		models["PlutusV4"] = append([]int64(nil), v4.GetValues()...)
	}
	return models
}

func (u *UtxoRpcChainContext) GenesisParams() (backend.GenesisParameters, error) {
	return u.GenesisParamsContext(context.Background())
}

// GenesisParamsContext reads the chain's genesis configuration with
// ReadGenesis. A server that implements ReadGenesis in none of utxorpc.v1,
// v1beta and v1alpha yields an error matching backend.ErrUnsupported.
// ReadGenesis is newer than the other queries, so a server may serve it in a
// different version from the one negotiated for them; all are tried.
func (u *UtxoRpcChainContext) GenesisParamsContext(ctx context.Context) (backend.GenesisParameters, error) {
	u.cacheMu.Lock()
	if u.cachedGenesis != nil && time.Since(u.genesisCacheAt) < cacheExpiry {
		gp := *u.cachedGenesis
		u.cacheMu.Unlock()
		return gp, nil
	}
	u.cacheMu.Unlock()

	msg, err := callEitherVersion(ctx, u,
		versionCalls[*query.ReadGenesisResponse]{
			v1: func(ctx context.Context) (*query.ReadGenesisResponse, error) {
				req := connect.NewRequest(&query.ReadGenesisRequest{})
				u.v1Client.addHeaders(req)
				resp, err := u.v1Client.query.ReadGenesis(ctx, req)
				if err != nil {
					return nil, err
				}
				return resp.Msg, nil
			},
			beta: func(ctx context.Context) (*query.ReadGenesisResponse, error) {
				req := connect.NewRequest(&betaquery.ReadGenesisRequest{})
				u.betaClient.AddHeadersToRequest(req)
				resp, err := u.betaClient.ReadGenesisWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &query.ReadGenesisResponse{})
			},
			alpha: func(ctx context.Context) (*query.ReadGenesisResponse, error) {
				req := connect.NewRequest(&alphaquery.ReadGenesisRequest{})
				u.alphaClient.AddHeadersToRequest(req)
				resp, err := u.alphaClient.ReadGenesisWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &query.ReadGenesisResponse{})
			},
		},
	)
	if err != nil {
		if isUnimplemented(err) {
			return backend.GenesisParameters{}, fmt.Errorf(
				"%w: %w",
				backend.NewUnsupportedError("UTxO RPC server", backend.CapabilityGenesisParams),
				err,
			)
		}
		return backend.GenesisParameters{}, err
	}

	genesis := msg.GetCardano()
	if genesis == nil {
		return backend.GenesisParameters{}, errors.New("no cardano genesis in response")
	}
	gp, err := genesisFromRpc(genesis)
	if err != nil {
		return backend.GenesisParameters{}, err
	}

	u.cacheMu.Lock()
	u.cachedGenesis = &gp
	u.genesisCacheAt = time.Now()
	u.cacheMu.Unlock()
	return gp, nil
}

// genesisFromRpc converts a UTxO RPC genesis configuration. Proto3 cannot tell
// an absent scalar from zero, so a zero where the ledger requires a positive
// value is treated as missing rather than passed on.
func genesisFromRpc(g *cardano.Genesis) (backend.GenesisParameters, error) {
	coeff := g.GetActiveSlotsCoeff()
	// The coefficient is a probability in (0, 1].
	if coeff == nil || coeff.GetDenominator() == 0 || coeff.GetNumerator() <= 0 ||
		int64(coeff.GetNumerator()) > int64(coeff.GetDenominator()) {
		return backend.GenesisParameters{}, fmt.Errorf("invalid active slots coefficient %v", coeff)
	}
	if g.GetEpochLength() == 0 {
		return backend.GenesisParameters{}, errors.New("genesis epoch length is missing")
	}
	// UTxO RPC reports slot length in milliseconds; GenesisParameters holds
	// whole seconds, so a length that is not one is rejected, not rounded.
	slotMillis := g.GetSlotLength()
	if slotMillis == 0 {
		return backend.GenesisParameters{}, errors.New("genesis slot length is missing")
	}
	if slotMillis%1000 != 0 {
		return backend.GenesisParameters{}, fmt.Errorf(
			"genesis slot length %d ms is not a whole number of seconds", slotMillis,
		)
	}
	if g.GetSystemStart() == "" {
		return backend.GenesisParameters{}, errors.New("genesis system start is missing")
	}
	systemStart, err := time.Parse(time.RFC3339, g.GetSystemStart())
	if err != nil {
		return backend.GenesisParameters{}, fmt.Errorf("invalid genesis system start %q: %w", g.GetSystemStart(), err)
	}
	supply := g.GetMaxLovelaceSupply()
	if supply == nil || supply.GetBigInt() == nil {
		return backend.GenesisParameters{}, errors.New("genesis max lovelace supply is missing")
	}
	maxSupply := bigIntToString(supply)
	if strings.HasPrefix(maxSupply, "-") {
		return backend.GenesisParameters{}, fmt.Errorf("negative genesis max lovelace supply %s", maxSupply)
	}

	gp := backend.GenesisParameters{
		ActiveSlotsCoefficient: float64(coeff.GetNumerator()) / float64(coeff.GetDenominator()),
		MaxLovelaceSupply:      maxSupply,
		SystemStart:            systemStart.Unix(),
	}
	fields := []struct {
		dst   *int
		value uint32
		name  string
	}{
		{&gp.UpdateQuorum, g.GetUpdateQuorum(), "update quorum"},
		{&gp.NetworkMagic, g.GetNetworkMagic(), "network magic"},
		{&gp.EpochLength, g.GetEpochLength(), "epoch length"},
		{&gp.SlotsPerKesPeriod, g.GetSlotsPerKesPeriod(), "slots per KES period"},
		{&gp.SlotLength, slotMillis / 1000, "slot length"},
		{&gp.MaxKesEvolutions, g.GetMaxKesEvolutions(), "max KES evolutions"},
		{&gp.SecurityParam, g.GetSecurityParam(), "security param"},
	}
	for _, field := range fields {
		value, err := backendutil.BoundedIntFromUint64(uint64(field.value), field.name)
		if err != nil {
			return backend.GenesisParameters{}, err
		}
		*field.dst = value
	}
	return gp, nil
}

func (u *UtxoRpcChainContext) NetworkId() uint8 {
	return u.networkId
}

func (u *UtxoRpcChainContext) CurrentEpoch() (uint64, error) {
	return u.CurrentEpochContext(context.Background())
}

// CurrentEpochContext computes the epoch of the chain tip from the era summary
// (ReadEraSummary), the tip slot, and the genesis epoch length:
// start.epoch + (tipSlot - start.slot) / epochLength, where start is the
// start of the era containing the tip. A server that implements
// ReadEraSummary in none of utxorpc.v1, v1beta and v1alpha yields an error
// matching backend.ErrUnsupported.
//
// The genesis epoch length is the Shelley-era length, so a tip inside a Byron
// era, which has a different one, is rejected rather than miscomputed. A
// Byron era is recognised by its name or by a protocol major version below 2
// in its parameters; an open era that carries neither cannot be told apart.
func (u *UtxoRpcChainContext) CurrentEpochContext(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tip, err := u.TipContext(ctx)
	if err != nil {
		return 0, err
	}
	genesis, err := u.GenesisParamsContext(ctx)
	if err != nil {
		return 0, err
	}
	if genesis.EpochLength <= 0 {
		return 0, errors.New("genesis epoch length is missing")
	}
	epochLength := uint64(genesis.EpochLength)

	eras, err := u.eraSummaryContext(ctx)
	if err != nil {
		return 0, err
	}
	epoch, err := epochAtSlot(eras, tip, epochLength)
	if err != nil {
		// Some malformations (overlapping eras, a gap at the tip) only show
		// once the tip is located, after the summary was cached; drop it so
		// the next call fetches a fresh one.
		u.cacheMu.Lock()
		u.cachedEras = nil
		u.cacheMu.Unlock()
		return 0, err
	}
	return epoch, nil
}

// eraSummaryContext reads the era summaries with ReadEraSummary. The summary
// only changes at era boundaries, so it shares the parameter cache lifetime.
func (u *UtxoRpcChainContext) eraSummaryContext(ctx context.Context) ([]*cardano.EraSummary, error) {
	u.cacheMu.Lock()
	if u.cachedEras != nil && time.Since(u.eraCacheAt) < cacheExpiry {
		eras := u.cachedEras
		u.cacheMu.Unlock()
		return eras, nil
	}
	u.cacheMu.Unlock()

	msg, err := callEitherVersion(ctx, u,
		versionCalls[*query.ReadEraSummaryResponse]{
			v1: func(ctx context.Context) (*query.ReadEraSummaryResponse, error) {
				req := connect.NewRequest(&query.ReadEraSummaryRequest{})
				u.v1Client.addHeaders(req)
				resp, err := u.v1Client.query.ReadEraSummary(ctx, req)
				if err != nil {
					return nil, err
				}
				return resp.Msg, nil
			},
			beta: func(ctx context.Context) (*query.ReadEraSummaryResponse, error) {
				req := connect.NewRequest(&betaquery.ReadEraSummaryRequest{})
				u.betaClient.AddHeadersToRequest(req)
				resp, err := u.betaClient.ReadEraSummaryWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &query.ReadEraSummaryResponse{})
			},
			alpha: func(ctx context.Context) (*query.ReadEraSummaryResponse, error) {
				req := connect.NewRequest(&alphaquery.ReadEraSummaryRequest{})
				u.alphaClient.AddHeadersToRequest(req)
				resp, err := u.alphaClient.ReadEraSummaryWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &query.ReadEraSummaryResponse{})
			},
		},
	)
	if err != nil {
		if isUnimplemented(err) {
			return nil, fmt.Errorf(
				"%w: %w",
				backend.NewUnsupportedError("UTxO RPC server", backend.CapabilityCurrentEpoch),
				err,
			)
		}
		return nil, err
	}
	summary := msg.GetCardano()
	if summary == nil {
		return nil, errors.New("no cardano era summary in response")
	}
	eras := summary.GetSummaries()
	if err := validateEraSummaries(eras); err != nil {
		return nil, err
	}

	u.cacheMu.Lock()
	u.cachedEras = eras
	u.eraCacheAt = time.Now()
	u.cacheMu.Unlock()
	return eras, nil
}

// validateEraSummaries rejects a summary no epoch can be computed from. It is
// checked before caching; faults that depend on the tip are caught by
// epochAtSlot, whose caller then drops the cached summary.
func validateEraSummaries(eras []*cardano.EraSummary) error {
	if len(eras) == 0 {
		return errors.New("era summary has no eras")
	}
	for _, era := range eras {
		if era.GetStart() == nil {
			return fmt.Errorf("era %q has no start boundary", era.GetName())
		}
		// An era may be empty: a network that forks past the early eras at
		// genesis lists them with end equal to start, and no slot falls in
		// them.
		if end := era.GetEnd(); end != nil && end.GetSlot() < era.GetStart().GetSlot() {
			return fmt.Errorf(
				"era %q ends at slot %d, before its start at slot %d",
				era.GetName(), end.GetSlot(), era.GetStart().GetSlot(),
			)
		}
	}
	return nil
}

// isByronEra reports whether era is a Byron era. Shelley introduced protocol
// major version 2, so a lower version identifies Byron even when the server
// leaves the era unnamed.
func isByronEra(era *cardano.EraSummary) bool {
	if strings.EqualFold(era.GetName(), "byron") {
		return true
	}
	version := era.GetProtocolParams().GetProtocolVersion()
	return version != nil && version.GetMajor() < 2
}

// epochAtSlot finds the single era with start.slot <= slot < end.slot (an
// absent end is open-ended) and returns start.epoch plus the whole epochs
// elapsed since. Entries are not assumed ordered; if zero or several eras
// contain the slot the summary is ambiguous and is rejected.
func epochAtSlot(eras []*cardano.EraSummary, slot, epochLength uint64) (uint64, error) {
	if epochLength == 0 {
		return 0, errors.New("epoch length is zero")
	}
	var match *cardano.EraSummary
	for _, era := range eras {
		start, end := era.GetStart(), era.GetEnd()
		if slot < start.GetSlot() || (end != nil && slot >= end.GetSlot()) {
			continue
		}
		if match != nil {
			return 0, fmt.Errorf(
				"eras %q and %q both contain slot %d", match.GetName(), era.GetName(), slot,
			)
		}
		match = era
	}
	if match == nil {
		return 0, fmt.Errorf("no era in the summary contains tip slot %d", slot)
	}
	if isByronEra(match) {
		return 0, fmt.Errorf("tip slot %d is in Byron era %q, whose epoch length differs from genesis", slot, match.GetName())
	}
	start, end := match.GetStart(), match.GetEnd()
	if end != nil {
		// A closed era has to agree with the genesis epoch length, which
		// also catches pre-Shelley eras that are not named as such.
		epochs := end.GetEpoch() - start.GetEpoch()
		span := end.GetSlot() - start.GetSlot()
		if end.GetEpoch() <= start.GetEpoch() || span%epochLength != 0 || span/epochLength != epochs {
			return 0, fmt.Errorf(
				"era %q spans %d slots over %d epochs, inconsistent with epoch length %d",
				match.GetName(), span, epochs, epochLength,
			)
		}
	}
	elapsed := (slot - start.GetSlot()) / epochLength
	if elapsed > math.MaxUint64-start.GetEpoch() {
		return 0, fmt.Errorf("epoch overflows for tip slot %d", slot)
	}
	return start.GetEpoch() + elapsed, nil
}

func (u *UtxoRpcChainContext) MaxTxFee() (uint64, error) {
	return u.MaxTxFeeContext(context.Background())
}

func (u *UtxoRpcChainContext) MaxTxFeeContext(ctx context.Context) (uint64, error) {
	pp, err := u.ProtocolParamsContext(ctx)
	if err != nil {
		return 0, err
	}
	return backend.ComputeMaxTxFee(pp)
}

func (u *UtxoRpcChainContext) Tip() (uint64, error) {
	return u.TipContext(context.Background())
}

func (u *UtxoRpcChainContext) TipContext(ctx context.Context) (uint64, error) {
	msg, err := callWithVersionFallback(ctx, u,
		versionCalls[*syncpb.ReadTipResponse]{
			v1: func(ctx context.Context) (*syncpb.ReadTipResponse, error) {
				req := connect.NewRequest(&syncpb.ReadTipRequest{})
				u.v1Client.addHeaders(req)
				resp, err := u.v1Client.sync.ReadTip(ctx, req)
				if err != nil {
					return nil, err
				}
				return resp.Msg, nil
			},
			beta: func(ctx context.Context) (*syncpb.ReadTipResponse, error) {
				req := connect.NewRequest(&betasync.ReadTipRequest{})
				u.betaClient.AddHeadersToRequest(req)
				resp, err := u.betaClient.ReadTipWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &syncpb.ReadTipResponse{})
			},
			alpha: func(ctx context.Context) (*syncpb.ReadTipResponse, error) {
				req := connect.NewRequest(&alphasync.ReadTipRequest{})
				u.alphaClient.AddHeadersToRequest(req)
				resp, err := u.alphaClient.ReadTipWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &syncpb.ReadTipResponse{})
			},
		},
	)
	if err != nil {
		return 0, err
	}
	tip := msg.GetTip()
	if tip == nil {
		return 0, errors.New("no tip in response")
	}
	return tip.GetSlot(), nil
}

func (u *UtxoRpcChainContext) Utxos(address common.Address) ([]common.Utxo, error) {
	return u.UtxosContext(context.Background(), address)
}

func (u *UtxoRpcChainContext) UtxosContext(ctx context.Context, address common.Address) ([]common.Utxo, error) {
	addrBytes, err := address.Bytes()
	if err != nil {
		return nil, fmt.Errorf("failed to get address bytes: %w", err)
	}

	var utxos []common.Utxo
	var references backendutil.UtxoReferenceSet
	seenTokens := make(map[string]struct{})
	var startToken string
	for {
		page, err := u.searchUtxosPage(ctx, addrBytes, startToken)
		if err != nil {
			if startToken == "" {
				return nil, err
			}
			return nil, fmt.Errorf(
				"failed to fetch UTxO RPC page after token %q: %w",
				startToken,
				err,
			)
		}
		for _, utxo := range page.utxos {
			if err := references.Add(utxo); err != nil {
				return nil, err
			}
		}
		utxos = append(utxos, page.utxos...)
		next := page.nextToken
		if next == "" {
			return utxos, nil
		}
		if _, seen := seenTokens[next]; seen {
			return nil, fmt.Errorf("UTxO RPC pagination repeated token %q", next)
		}
		seenTokens[next] = struct{}{}
		startToken = next
	}
}

// utxoPage is one page of a UTxO search, already converted to Apollo's types.
type utxoPage struct {
	utxos     []common.Utxo
	nextToken string
}

// searchUtxosPage fetches one page of UTxOs for an address. An empty startToken
// requests the first page.
//
// Each version converts its own response rather than reprojecting one onto
// another. Apollo reads only native_bytes and txo_ref, which every version
// declares identically, so this costs no duplicated logic -- the conversion
// lives once in utxoFromParts -- and it avoids a marshal/unmarshal round trip
// per page as well as any dependence on the parsed Cardano value structures
// agreeing between versions.
//
// v1 and v1beta declare start_token as proto3 optional so they take a pointer,
// while v1alpha declares it as a plain string. GetNextToken() returns a string
// in all three and yields "" for an absent token, so the caller's termination
// check is the same either way.
func (u *UtxoRpcChainContext) searchUtxosPage(
	ctx context.Context,
	addrBytes []byte,
	startToken string,
) (utxoPage, error) {
	var token *string
	if startToken != "" {
		token = &startToken
	}
	maxItems := int32(maxRpcPageItems)
	return callWithVersionFallback(ctx, u, versionCalls[utxoPage]{
		v1: func(ctx context.Context) (utxoPage, error) {
			req := connect.NewRequest(&query.SearchUtxosRequest{
				MaxItems: &maxItems,
				Predicate: &query.UtxoPredicate{
					Match: &query.AnyUtxoPattern{
						UtxoPattern: &query.AnyUtxoPattern_Cardano{
							Cardano: &cardano.TxOutputPattern{
								Address: &cardano.AddressPattern{
									ExactAddress: addrBytes,
								},
							},
						},
					},
				},
				StartToken: token,
			})
			u.v1Client.addHeaders(req)
			resp, err := u.v1Client.query.SearchUtxos(ctx, req)
			if err != nil {
				return utxoPage{}, err
			}
			return utxoPageFrom(resp.Msg.GetItems(), resp.Msg.GetNextToken(), utxoFromRpc)
		},
		beta: func(ctx context.Context) (utxoPage, error) {
			req := connect.NewRequest(&betaquery.SearchUtxosRequest{
				MaxItems: &maxItems,
				Predicate: &betaquery.UtxoPredicate{
					Match: &betaquery.AnyUtxoPattern{
						UtxoPattern: &betaquery.AnyUtxoPattern_Cardano{
							Cardano: &betacardano.TxOutputPattern{
								Address: &betacardano.AddressPattern{
									ExactAddress: addrBytes,
								},
							},
						},
					},
				},
				StartToken: token,
			})
			u.betaClient.AddHeadersToRequest(req)
			resp, err := u.betaClient.SearchUtxosWithContext(ctx, req)
			if err != nil {
				return utxoPage{}, err
			}
			return utxoPageFrom(resp.Msg.GetItems(), resp.Msg.GetNextToken(), utxoFromRpcBeta)
		},
		alpha: func(ctx context.Context) (utxoPage, error) {
			req := connect.NewRequest(&alphaquery.SearchUtxosRequest{
				MaxItems: maxRpcPageItems,
				Predicate: &alphaquery.UtxoPredicate{
					Match: &alphaquery.AnyUtxoPattern{
						UtxoPattern: &alphaquery.AnyUtxoPattern_Cardano{
							Cardano: &alphacardano.TxOutputPattern{
								Address: &alphacardano.AddressPattern{
									ExactAddress: addrBytes,
								},
							},
						},
					},
				},
				StartToken: startToken,
			})
			u.alphaClient.AddHeadersToRequest(req)
			resp, err := u.alphaClient.SearchUtxosWithContext(ctx, req)
			if err != nil {
				return utxoPage{}, err
			}
			return utxoPageFrom(resp.Msg.GetItems(), resp.Msg.GetNextToken(), utxoFromRpcAlpha)
		},
	})
}

// utxoPageFrom converts one version's page of UTxO items, rejecting a page
// larger than the requested maximum.
func utxoPageFrom[T any](
	items []T,
	nextToken string,
	convert func(T) (common.Utxo, error),
) (utxoPage, error) {
	if len(items) > maxRpcPageItems {
		return utxoPage{}, fmt.Errorf("UTxO RPC returned %d items in a page, maximum %d", len(items), maxRpcPageItems)
	}
	utxos, err := convertUtxoItems(items, convert)
	if err != nil {
		return utxoPage{}, err
	}
	return utxoPage{utxos: utxos, nextToken: nextToken}, nil
}

func (u *UtxoRpcChainContext) SubmitTx(txCbor []byte) (common.Blake2b256, error) {
	return u.SubmitTxContext(context.Background(), txCbor)
}

func (u *UtxoRpcChainContext) SubmitTxContext(ctx context.Context, txCbor []byte) (common.Blake2b256, error) {
	msg, err := callWithVersionFallback(ctx, u,
		versionCalls[*submit.SubmitTxResponse]{
			v1: func(ctx context.Context) (*submit.SubmitTxResponse, error) {
				req := connect.NewRequest(&submit.SubmitTxRequest{
					Tx: &submit.AnyChainTx{
						Type: &submit.AnyChainTx_Raw{Raw: txCbor},
					},
				})
				u.v1Client.addHeaders(req)
				resp, err := u.v1Client.submit.SubmitTx(ctx, req)
				if err != nil {
					return nil, err
				}
				return resp.Msg, nil
			},
			beta: func(ctx context.Context) (*submit.SubmitTxResponse, error) {
				req := connect.NewRequest(&betasubmit.SubmitTxRequest{
					Tx: &betasubmit.AnyChainTx{
						Type: &betasubmit.AnyChainTx_Raw{Raw: txCbor},
					},
				})
				u.betaClient.AddHeadersToRequest(req)
				resp, err := u.betaClient.SubmitTxWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &submit.SubmitTxResponse{})
			},
			alpha: func(ctx context.Context) (*submit.SubmitTxResponse, error) {
				req := connect.NewRequest(&alphasubmit.SubmitTxRequest{
					Tx: &alphasubmit.AnyChainTx{
						Type: &alphasubmit.AnyChainTx_Raw{Raw: txCbor},
					},
				})
				u.alphaClient.AddHeadersToRequest(req)
				resp, err := u.alphaClient.SubmitTxWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &submit.SubmitTxResponse{})
			},
		},
	)
	if err != nil {
		return common.Blake2b256{}, err
	}
	ref := msg.GetRef()
	if len(ref) == 0 {
		return common.Blake2b256{}, errors.New("no tx ref in submit response")
	}
	if len(ref) != common.Blake2b256Size {
		return common.Blake2b256{}, fmt.Errorf("invalid tx ref length: expected %d bytes, got %d", common.Blake2b256Size, len(ref))
	}
	var result common.Blake2b256
	copy(result[:], ref)
	if err := backend.VerifySubmittedTxID(txCbor, result); err != nil {
		return common.Blake2b256{}, err
	}
	return result, nil
}

// EvaluateTx evaluates the scripts in a transaction. UTxO RPC has no wire
// field for additional/resolved UTxOs, so off-chain or chained inputs cannot
// be evaluated by this backend.
func (u *UtxoRpcChainContext) EvaluateTx(txCbor []byte, additionalUtxos []common.Utxo) (map[common.RedeemerKey]common.ExUnits, error) {
	return u.EvaluateTxContext(context.Background(), txCbor, additionalUtxos)
}

func (u *UtxoRpcChainContext) EvaluateTxContext(
	ctx context.Context,
	txCbor []byte,
	additionalUtxos []common.Utxo,
) (map[common.RedeemerKey]common.ExUnits, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(additionalUtxos) > 0 {
		return nil, backend.NewUnsupportedError("UTxO RPC", backend.CapabilityEvaluateTxAdditionalUtxos)
	}
	expected, err := expectedRedeemerKeys(txCbor)
	if err != nil {
		return nil, err
	}
	msg, err := callWithVersionFallback(ctx, u,
		versionCalls[*submit.EvalTxResponse]{
			v1: func(ctx context.Context) (*submit.EvalTxResponse, error) {
				req := connect.NewRequest(&submit.EvalTxRequest{
					Tx: &submit.AnyChainTx{
						Type: &submit.AnyChainTx_Raw{Raw: txCbor},
					},
				})
				u.v1Client.addHeaders(req)
				resp, err := u.v1Client.submit.EvalTx(ctx, req)
				if err != nil {
					return nil, err
				}
				return resp.Msg, nil
			},
			beta: func(ctx context.Context) (*submit.EvalTxResponse, error) {
				req := connect.NewRequest(&betasubmit.EvalTxRequest{
					Tx: &betasubmit.AnyChainTx{
						Type: &betasubmit.AnyChainTx_Raw{Raw: txCbor},
					},
				})
				u.betaClient.AddHeadersToRequest(req)
				resp, err := u.betaClient.EvalTxWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &submit.EvalTxResponse{})
			},
			alpha: func(ctx context.Context) (*submit.EvalTxResponse, error) {
				req := connect.NewRequest(&alphasubmit.EvalTxRequest{
					Tx: &alphasubmit.AnyChainTx{
						Type: &alphasubmit.AnyChainTx_Raw{Raw: txCbor},
					},
				})
				u.alphaClient.AddHeadersToRequest(req)
				resp, err := u.alphaClient.EvalTxWithContext(ctx, req)
				if err != nil {
					return nil, err
				}
				return transcodeTo(resp.Msg, &submit.EvalTxResponse{})
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("evaluate transaction: %w", err)
	}
	return evalTxResponseToExpectedExUnits(msg, expected)
}

// evalTxResponseToExUnits converts an EvalTxResponse into a redeemer ExUnits
// map. A missing report, missing cardano report, or zero evaluation results
// is an error: returning an empty map with a nil error would let callers
// silently keep zero execution budgets for their redeemers.
func evalTxResponseToExUnits(msg *submit.EvalTxResponse) (map[common.RedeemerKey]common.ExUnits, error) {
	return parseEvalTxResponse(msg, utxorpcPurposeToRedeemerTag)
}

func evalTxResponseToExpectedExUnits(
	msg *submit.EvalTxResponse,
	expected map[common.RedeemerKey]struct{},
) (map[common.RedeemerKey]common.ExUnits, error) {
	standard, standardErr := parseEvalTxResponse(msg, utxorpcPurposeToRedeemerTag)
	var evaluationErr *EvaluationError
	if errors.As(standardErr, &evaluationErr) {
		return nil, standardErr
	}
	fallback, fallbackErr := parseEvalTxResponse(msg, utxorpcZeroBasedPurposeToRedeemerTag)

	standardMatches := standardErr == nil && sameRedeemerKeySet(standard, expected)
	fallbackMatches := fallbackErr == nil && sameRedeemerKeySet(fallback, expected)
	switch {
	case standardMatches && fallbackMatches:
		if !sameRedeemerKeySet(standard, redeemerKeySet(fallback)) {
			return nil, fmt.Errorf(
				"ambiguous redeemer purpose encoding: expected keys %s; standard observed keys %s; zero-based observed keys %s",
				formatRedeemerKeys(redeemerKeySet(expected)),
				formatRedeemerKeys(redeemerKeySet(standard)),
				formatRedeemerKeys(redeemerKeySet(fallback)),
			)
		}
		return standard, nil
	case standardMatches:
		return standard, nil
	case fallbackMatches:
		return fallback, nil
	default:
		return nil, fmt.Errorf(
			"redeemer purpose encoding does not match transaction: expected keys %s; standard observed keys %s (%v); zero-based observed keys %s (%v)",
			formatRedeemerKeys(redeemerKeySet(expected)),
			formatRedeemerKeys(redeemerKeySet(standard)),
			standardErr,
			formatRedeemerKeys(redeemerKeySet(fallback)),
			fallbackErr,
		)
	}
}

func expectedRedeemerKeys(txCbor []byte) (map[common.RedeemerKey]struct{}, error) {
	tx, err := decodeSubmittedTx(txCbor)
	if err != nil {
		return nil, fmt.Errorf("failed to decode submitted transaction: %w", err)
	}
	expected := make(map[common.RedeemerKey]struct{})
	if witnesses := tx.Witnesses(); witnesses != nil {
		if redeemers := witnesses.Redeemers(); redeemers != nil {
			for key := range redeemers.Iter() {
				expected[key] = struct{}{}
			}
		}
	}
	return expected, nil
}

// decodeSubmittedTx decodes a Conway or Dijkstra transaction. Apollo encodes
// Conway transactions with is_valid and Dijkstra ones without it, so a
// three-component envelope identifies Dijkstra when the type check cannot.
func decodeSubmittedTx(txCbor []byte) (common.Transaction, error) {
	txType, err := ledger.DetermineTransactionType(txCbor)
	isDijkstra := err == nil && txType == ledger.TxTypeDijkstra
	if !isDijkstra {
		var envelope []cbor.RawMessage
		if _, decodeErr := cbor.Decode(txCbor, &envelope); decodeErr == nil && len(envelope) == 3 {
			isDijkstra = true
		}
	}
	if isDijkstra {
		return dijkstra.NewDijkstraTransactionFromCbor(txCbor)
	}
	return conway.NewConwayTransactionFromCbor(txCbor)
}

func parseEvalTxResponse(
	msg *submit.EvalTxResponse,
	mapPurpose func(cardano.RedeemerPurpose) (common.RedeemerTag, error),
) (map[common.RedeemerKey]common.ExUnits, error) {
	if msg == nil {
		return nil, errors.New("empty evaluate response")
	}
	report := msg.GetReport()
	if report == nil {
		return nil, errors.New("no evaluation report in response")
	}
	cardanoReport := report.GetCardano()
	if cardanoReport == nil {
		return nil, errors.New("no cardano evaluation report in response")
	}
	if responseErrors := cardanoReport.GetErrors(); len(responseErrors) > 0 {
		messages := make([]string, 0, len(responseErrors))
		for _, responseError := range responseErrors {
			message := strings.TrimSpace(responseError.GetMsg())
			if message != "" {
				messages = append(messages, message)
			}
		}
		if len(messages) == 0 {
			messages = []string{"script evaluation failed without an error message"}
		}
		return nil, &EvaluationError{Messages: messages}
	}
	result := make(map[common.RedeemerKey]common.ExUnits)
	for _, redeemer := range cardanoReport.GetRedeemers() {
		tag, err := mapPurpose(redeemer.GetPurpose())
		if err != nil {
			return result, fmt.Errorf("failed to map redeemer purpose: %w", err)
		}
		key := common.RedeemerKey{
			Tag:   tag,
			Index: redeemer.GetIndex(),
		}
		if _, exists := result[key]; exists {
			return result, fmt.Errorf("duplicate evaluation report for redeemer %d:%d", tag, redeemer.GetIndex())
		}
		eu := redeemer.GetExUnits()
		if eu == nil {
			return result, fmt.Errorf("no ExUnits in evaluation report for redeemer %d:%d", tag, redeemer.GetIndex())
		}
		mem := eu.GetMemory()
		steps := eu.GetSteps()
		if mem > math.MaxInt64 || steps > math.MaxInt64 {
			return result, fmt.Errorf("ExUnits overflow: memory=%d steps=%d", mem, steps)
		}
		result[key] = common.ExUnits{
			Memory: int64(mem),
			Steps:  int64(steps),
		}
	}
	if len(result) == 0 {
		return nil, errors.New("script evaluation returned no results")
	}
	return result, nil
}

func redeemerKeySet[V any](values map[common.RedeemerKey]V) map[common.RedeemerKey]struct{} {
	keys := make(map[common.RedeemerKey]struct{}, len(values))
	for key := range values {
		keys[key] = struct{}{}
	}
	return keys
}

func sameRedeemerKeySet[V any](actual map[common.RedeemerKey]V, expected map[common.RedeemerKey]struct{}) bool {
	if len(actual) != len(expected) {
		return false
	}
	for key := range actual {
		if _, ok := expected[key]; !ok {
			return false
		}
	}
	return true
}

func formatRedeemerKeys(keys map[common.RedeemerKey]struct{}) string {
	sorted := make([]common.RedeemerKey, 0, len(keys))
	for key := range keys {
		sorted = append(sorted, key)
	}
	sort.Slice(sorted, func(i, j int) bool {
		return common.CompareRedeemerKeys(sorted[i], sorted[j]) < 0
	})
	formatted := make([]string, 0, len(sorted))
	for _, key := range sorted {
		formatted = append(formatted, fmt.Sprintf("%d:%d", key.Tag, key.Index))
	}
	return "[" + strings.Join(formatted, ", ") + "]"
}

func (u *UtxoRpcChainContext) UtxoByRef(txHash common.Blake2b256, index uint32) (*common.Utxo, error) {
	return u.UtxoByRefContext(context.Background(), txHash, index)
}

func (u *UtxoRpcChainContext) UtxoByRefContext(
	ctx context.Context,
	txHash common.Blake2b256,
	index uint32,
) (*common.Utxo, error) {
	// Converted per version rather than reprojected: see searchUtxosPage.
	found, err := callWithVersionFallback(ctx, u, versionCalls[[]common.Utxo]{
		v1: func(ctx context.Context) ([]common.Utxo, error) {
			req := connect.NewRequest(&query.ReadUtxosRequest{
				Keys: []*query.TxoRef{
					{Hash: txHash.Bytes(), Index: index},
				},
			})
			u.v1Client.addHeaders(req)
			resp, err := u.v1Client.query.ReadUtxos(ctx, req)
			if err != nil {
				return nil, err
			}
			return convertUtxoItems(resp.Msg.GetItems(), utxoFromRpc)
		},
		beta: func(ctx context.Context) ([]common.Utxo, error) {
			req := connect.NewRequest(&betaquery.ReadUtxosRequest{
				Keys: []*betaquery.TxoRef{
					{Hash: txHash.Bytes(), Index: index},
				},
			})
			u.betaClient.AddHeadersToRequest(req)
			resp, err := u.betaClient.ReadUtxosWithContext(ctx, req)
			if err != nil {
				return nil, err
			}
			return convertUtxoItems(resp.Msg.GetItems(), utxoFromRpcBeta)
		},
		alpha: func(ctx context.Context) ([]common.Utxo, error) {
			req := connect.NewRequest(&alphaquery.ReadUtxosRequest{
				Keys: []*alphaquery.TxoRef{
					{Hash: txHash.Bytes(), Index: index},
				},
			})
			u.alphaClient.AddHeadersToRequest(req)
			resp, err := u.alphaClient.ReadUtxosWithContext(ctx, req)
			if err != nil {
				return nil, err
			}
			return convertUtxoItems(resp.Msg.GetItems(), utxoFromRpcAlpha)
		},
	})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, errors.New("utxo not found")
	}
	utxo := found[0]
	if err := backend.ValidateUtxoRef(&utxo, txHash, index); err != nil {
		return nil, err
	}
	return &utxo, nil
}

func (u *UtxoRpcChainContext) ScriptCbor(scriptHash common.Blake2b224) ([]byte, error) {
	return u.ScriptCborContext(context.Background(), scriptHash)
}

func (u *UtxoRpcChainContext) ScriptCborContext(ctx context.Context, _ common.Blake2b224) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, backend.NewUnsupportedError("UTxO RPC", backend.CapabilityScriptCbor)
}

func utxoFromRpc(item *query.AnyUtxoData) (common.Utxo, error) {
	ref := item.GetTxoRef()
	return utxoFromParts(item.GetNativeBytes(), ref.GetHash(), ref.GetIndex())
}

// convertUtxoItems maps a version's UTxO items through its converter.
func convertUtxoItems[T any](
	items []T,
	convert func(T) (common.Utxo, error),
) ([]common.Utxo, error) {
	out := make([]common.Utxo, 0, len(items))
	for _, item := range items {
		utxo, err := convert(item)
		if err != nil {
			return nil, err
		}
		out = append(out, utxo)
	}
	return out, nil
}

// utxoFromRpcBeta is the v1beta counterpart of utxoFromRpc.
func utxoFromRpcBeta(item *betaquery.AnyUtxoData) (common.Utxo, error) {
	ref := item.GetTxoRef()
	return utxoFromParts(item.GetNativeBytes(), ref.GetHash(), ref.GetIndex())
}

// utxoFromRpcAlpha is the v1alpha counterpart of utxoFromRpc.
//
// Apollo reads only native_bytes and txo_ref from a UTxO response, and every
// proto version declares those identically, so each version converts its own
// response and shares utxoFromParts. That avoids reprojecting these messages
// between versions, which would mean a marshal/unmarshal round trip per page
// and a dependency on the parsed Cardano value structures agreeing -- they
// nearly do, but v1alpha carries Asset.mint_coin and Multiasset.redeemer with
// no counterpart in the newer versions.
func utxoFromRpcAlpha(item *alphaquery.AnyUtxoData) (common.Utxo, error) {
	ref := item.GetTxoRef()
	return utxoFromParts(item.GetNativeBytes(), ref.GetHash(), ref.GetIndex())
}

// utxoFromParts builds a UTxO from the raw output CBOR and its reference.
func utxoFromParts(
	nativeBytes []byte,
	refHash []byte,
	refIndex uint32,
) (common.Utxo, error) {
	if len(nativeBytes) == 0 {
		return common.Utxo{}, fmt.Errorf("no native bytes for utxo %s#%d",
			hex.EncodeToString(refHash), refIndex)
	}

	// Parse the CBOR-encoded transaction output
	output, err := babbage.NewBabbageTransactionOutputFromCbor(nativeBytes)
	if err != nil {
		return common.Utxo{}, fmt.Errorf("failed to parse utxo CBOR: %w", err)
	}

	if len(refHash) != common.Blake2b256Size {
		return common.Utxo{}, fmt.Errorf("invalid tx hash length: expected %d bytes, got %d", common.Blake2b256Size, len(refHash))
	}
	var txId common.Blake2b256
	copy(txId[:], refHash)

	input := shelley.ShelleyTransactionInput{
		TxId:        txId,
		OutputIndex: refIndex,
	}
	return common.Utxo{
		Id:     input,
		Output: output,
	}, nil
}

// utxorpcPurposeToRedeemerTag maps UTxO RPC redeemer purpose enum to gouroboros RedeemerTag.
// UTxO RPC uses 1-based enum (SPEND=1, MINT=2, ...) while gouroboros uses 0-based (Spend=0, Mint=1, ...).
func utxorpcPurposeToRedeemerTag(purpose cardano.RedeemerPurpose) (common.RedeemerTag, error) {
	switch purpose {
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND:
		return common.RedeemerTagSpend, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_MINT:
		return common.RedeemerTagMint, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_CERT:
		return common.RedeemerTagCert, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_REWARD:
		return common.RedeemerTagReward, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_VOTE:
		return common.RedeemerTagVoting, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_PROPOSE:
		return common.RedeemerTagProposing, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_GUARDING:
		return common.RedeemerTagGuarding, nil
	default:
		return 0, fmt.Errorf("unsupported redeemer purpose: %d", purpose)
	}
}

func utxorpcZeroBasedPurposeToRedeemerTag(purpose cardano.RedeemerPurpose) (common.RedeemerTag, error) {
	switch purpose {
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_UNSPECIFIED:
		return common.RedeemerTagSpend, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_SPEND:
		return common.RedeemerTagMint, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_MINT:
		return common.RedeemerTagCert, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_CERT:
		return common.RedeemerTagReward, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_REWARD:
		return common.RedeemerTagVoting, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_VOTE:
		return common.RedeemerTagProposing, nil
	case cardano.RedeemerPurpose_REDEEMER_PURPOSE_PROPOSE:
		return common.RedeemerTagGuarding, nil
	default:
		return 0, fmt.Errorf("unsupported zero-based redeemer purpose: %d", purpose)
	}
}
