package storage

import (
	"errors"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// Schema 12 has no transport information. Schema 13 represents "no proxy"
// explicitly as {} so deleting the setting cannot downgrade a pinned run.
func validateTransport(run RunMetadata) error {
	proxy := run.BuilderTransport
	required := run.RoleModes.Builder == workflow.RoleModeExecutor && run.StorageSchemaVersion == StorageSchemaVersion
	if required != (proxy != nil) {
		return errors.New("builder transport does not match executor mode and storage version")
	}
	if proxy != nil {
		for name, value := range map[string]string{
			"HTTP_PROXY": proxy.HTTPProxy, "HTTPS_PROXY": proxy.HTTPSProxy, "ALL_PROXY": proxy.ALLProxy, "NO_PROXY": proxy.NOProxy,
		} {
			if value != "" {
				if err := isolation.ValidateSafeProxyEnvValue(name, value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
