//go:build !windows

package relay

import (
	"encoding/json"
	"fmt"
)

const dpapiFormatTag = "dpapi-v1"

type encryptedCredentialsEnvelope struct {
	Format string `json:"format"`
	Data   string `json:"data"`
}

func protectCredentialsData(plain []byte) ([]byte, error) {
	return plain, nil
}

func unprotectCredentialsData(raw []byte) ([]byte, bool, error) {
	var env encryptedCredentialsEnvelope
	if err := json.Unmarshal(raw, &env); err == nil && env.Format == dpapiFormatTag {
		return nil, false, fmt.Errorf("credentials are encrypted with Windows DPAPI and cannot be decrypted on this OS")
	}
	return raw, false, nil
}
