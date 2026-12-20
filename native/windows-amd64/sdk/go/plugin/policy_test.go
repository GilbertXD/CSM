package plugin_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
	"github.com/GilbertXD/CSM/sdk/go/plugintest"
)

type legacy struct{ plugin.Handler }
type describer struct{ legacy }

func (describer) DescribePolicy(context.Context, cepp.DescribePolicyParams) (cepp.DescribePolicyResult, error) {
	return cepp.DescribePolicyResult{Source: "live"}, nil
}

func TestPolicyDescriberOptional(t *testing.T) {
	good := cepp.DescribePolicyParams{Config: json.RawMessage("{}"), CLIVersion: "1.2.3", AuthMode: "none"}
	for _, tc := range []struct {
		h      plugin.Handler
		params any
		want   cepp.RPCErrorCode
	}{
		{legacy{}, good, cepp.RPCMethodNotFound},
		{describer{}, good, cepp.RPCInternalError},
		{describer{}, cepp.DescribePolicyParams{}, cepp.RPCInvalidParams},
		{describer{}, json.RawMessage(`{"config":{},"auth_mode":"none","cli_version":"bad"}`), cepp.RPCInvalidParams},
		{describer{}, json.RawMessage(`{"config":{},"auth_mode":"none","cli_version":"1.0.0","prompt":"no"}`), cepp.RPCInvalidParams},
	} {
		var out cepp.DescribePolicyResult
		err := plugintest.NewInProcess(tc.h).Call(t.Context(), cepp.MethodDescribePolicy, tc.params, &out)
		var rpc *plugintest.RPCError
		if !errors.As(err, &rpc) || rpc.Code != tc.want {
			t.Errorf("expected %d, got %v", tc.want, err)
		}
	}
}
