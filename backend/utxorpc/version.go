package utxorpc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
)

// protoVersion identifies which UTxO RPC proto package a server answers on.
//
// The connect protocol derives the request path from the protobuf package, so
// utxorpc.v1, utxorpc.v1beta and utxorpc.v1alpha are distinct services that a
// server may expose independently. Dolos serves v1beta and v1alpha on the same
// port, and older deployments serve only v1alpha.
type protoVersion int

const (
	// protoVersionUnknown means no call has succeeded yet, so the server's
	// supported version has not been established.
	protoVersionUnknown protoVersion = iota
	protoVersionV1
	protoVersionV1Beta
	protoVersionV1Alpha
)

// versionPreference is the order in which versions are tried before one is
// negotiated: newest first, because only v1 carries the Dijkstra fields.
var versionPreference = []protoVersion{protoVersionV1, protoVersionV1Beta, protoVersionV1Alpha}

func (v protoVersion) String() string {
	switch v {
	case protoVersionV1:
		return "v1"
	case protoVersionV1Beta:
		return "v1beta"
	case protoVersionV1Alpha:
		return "v1alpha"
	default:
		return "unknown"
	}
}

// versionCalls holds one implementation of a request per proto version. Each
// returns the v1 response type, reprojecting the older versions onto it.
type versionCalls[T any] struct {
	v1    func(context.Context) (T, error)
	beta  func(context.Context) (T, error)
	alpha func(context.Context) (T, error)
}

func (c versionCalls[T]) forVersion(v protoVersion) func(context.Context) (T, error) {
	switch v {
	case protoVersionV1:
		return c.v1
	case protoVersionV1Beta:
		return c.beta
	case protoVersionV1Alpha:
		return c.alpha
	default:
		return nil
	}
}

// negotiatedVersion returns the version already established for this context,
// or protoVersionUnknown if none has been.
func (u *UtxoRpcChainContext) negotiatedVersion() protoVersion {
	u.versionMu.Lock()
	defer u.versionMu.Unlock()
	return u.version
}

// rememberVersion records the version that answered, so later calls go straight
// to it instead of probing again.
func (u *UtxoRpcChainContext) rememberVersion(v protoVersion) {
	u.versionMu.Lock()
	defer u.versionMu.Unlock()
	u.version = v
}

// isUnimplemented reports whether err means the server does not serve the
// requested service at all.
//
// Only this condition triggers a fallback. A transport failure, timeout,
// cancellation or authentication error says nothing about which proto version
// the server speaks, and retrying those against another version would both
// multiply the failure latency and mask the real cause.
func isUnimplemented(err error) bool {
	if err == nil {
		return false
	}
	return connect.CodeOf(err) == connect.CodeUnimplemented
}

// callWithVersionFallback runs a request against v1 and, only while the server
// reports a version unimplemented, retries it against v1beta and then v1alpha.
//
// The version that answers is memoized for the lifetime of the chain context,
// so a server without v1 costs one or two extra round trips on the first call
// rather than on every call.
func callWithVersionFallback[T any](
	ctx context.Context,
	u *UtxoRpcChainContext,
	calls versionCalls[T],
) (T, error) {
	if v := u.negotiatedVersion(); v != protoVersionUnknown {
		return calls.forVersion(v)(ctx)
	}
	return tryVersions(ctx, versionPreference, calls, u.rememberVersion)
}

// callEitherVersion runs a request against the negotiated version, or v1
// before one is negotiated, and retries it against the remaining versions in
// preference order only while each reports it unimplemented. Unlike
// callWithVersionFallback it neither follows a failed negotiation nor changes
// the negotiated version: it is for RPCs that a server may implement in only
// one version even though every other call is served by another.
func callEitherVersion[T any](
	ctx context.Context,
	u *UtxoRpcChainContext,
	calls versionCalls[T],
) (T, error) {
	order := versionPreference
	if negotiated := u.negotiatedVersion(); negotiated != protoVersionUnknown {
		order = make([]protoVersion, 0, len(versionPreference))
		order = append(order, negotiated)
		for _, v := range versionPreference {
			if v != negotiated {
				order = append(order, v)
			}
		}
	}
	return tryVersions(ctx, order, calls, nil)
}

// tryVersions calls each version in order until one answers with anything
// other than UNIMPLEMENTED. remember, when non-nil, records a version that
// succeeds. An error from the first version is returned as-is; an error from
// a later one is wrapped to name the versions that were unimplemented.
func tryVersions[T any](
	ctx context.Context,
	order []protoVersion,
	calls versionCalls[T],
	remember func(protoVersion),
) (T, error) {
	var (
		result T
		err    error
	)
	for i, v := range order {
		result, err = calls.forVersion(v)(ctx)
		if err == nil {
			if remember != nil {
				remember(v)
			}
			return result, nil
		}
		if isUnimplemented(err) {
			continue
		}
		if i == 0 {
			// Not a version problem: report it as-is and stay unnegotiated so
			// a later call can still establish the version.
			return result, err
		}
		return result, fmt.Errorf(
			"%s unimplemented, and the utxorpc.%s fallback failed: %w",
			versionList(order[:i]), v, err,
		)
	}
	return result, fmt.Errorf("server implements none of %s: %w", versionList(order), err)
}

// versionList names versions as "utxorpc.v1, utxorpc.v1beta and utxorpc.v1alpha".
func versionList(versions []protoVersion) string {
	names := make([]string, len(versions))
	for i, v := range versions {
		names[i] = "utxorpc." + v.String()
	}
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// transcode reprojects a v1beta or v1alpha message onto its v1 counterpart so
// the conversion helpers in this package only ever read v1 types.
//
// This is sound because the proto packages assign the same field numbers to
// every message Apollo reprojects, which is what protobuf wire compatibility
// depends on; the newer packages only add fields and messages.
// TestProtoPackagesRemainWireCompatible pins that property so a future
// divergence fails a test rather than silently dropping fields, and the
// unknown-field check below fails at runtime if a field ever arrives that the
// destination cannot represent.
func transcode(src, dst proto.Message) error {
	encoded, err := proto.Marshal(src)
	if err != nil {
		return fmt.Errorf("failed to encode %s: %w", src.ProtoReflect().Descriptor().FullName(), err)
	}
	if err := proto.Unmarshal(encoded, dst); err != nil {
		return fmt.Errorf("failed to reproject %s onto %s: %w",
			src.ProtoReflect().Descriptor().FullName(), dst.ProtoReflect().Descriptor().FullName(), err)
	}
	if unknown := dst.ProtoReflect().GetUnknown(); len(unknown) > 0 {
		return fmt.Errorf(
			"%s carries %d bytes of fields that %s cannot represent; "+
				"the proto packages have diverged",
			src.ProtoReflect().Descriptor().FullName(), len(unknown), dst.ProtoReflect().Descriptor().FullName(),
		)
	}
	return nil
}

// transcodeTo converts a v1beta or v1alpha message into a freshly allocated v1
// message of the requested type.
func transcodeTo[T proto.Message](src proto.Message, dst T) (T, error) {
	if src == nil || !src.ProtoReflect().IsValid() {
		var zero T
		return zero, errors.New("empty response")
	}
	if err := transcode(src, dst); err != nil {
		var zero T
		return zero, err
	}
	return dst, nil
}
