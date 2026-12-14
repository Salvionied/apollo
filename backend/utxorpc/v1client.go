package utxorpc

import (
	"connectrpc.com/connect"
	"github.com/utxorpc/go-codegen/utxorpc/v1/query/queryconnect"
	"github.com/utxorpc/go-codegen/utxorpc/v1/submit/submitconnect"
	"github.com/utxorpc/go-codegen/utxorpc/v1/sync/syncconnect"
)

// v1Client holds the utxorpc.v1 service clients. go-sdk builds only v1beta
// and v1alpha clients, so these are built directly from the generated connect
// code, with the transport, gRPC protocol and response bound the other
// versions use.
type v1Client struct {
	query   queryconnect.QueryServiceClient
	submit  submitconnect.SubmitServiceClient
	sync    syncconnect.SyncServiceClient
	headers map[string]string
}

func newV1Client(httpClient connect.HTTPClient, baseUrl string, headers map[string]string) *v1Client {
	opts := []connect.ClientOption{connect.WithGRPC(), connect.WithReadMaxBytes(maxRpcResponseBytes)}
	return &v1Client{
		query:   queryconnect.NewQueryServiceClient(httpClient, baseUrl, opts...),
		submit:  submitconnect.NewSubmitServiceClient(httpClient, baseUrl, opts...),
		sync:    syncconnect.NewSyncServiceClient(httpClient, baseUrl, opts...),
		headers: headers,
	}
}

// addHeaders sets the configured headers on a request.
func (c *v1Client) addHeaders(req connect.AnyRequest) {
	for key, value := range c.headers {
		req.Header().Set(key, value)
	}
}
