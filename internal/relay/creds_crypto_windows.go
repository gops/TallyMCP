//go:build windows

package relay

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	dpapiFormatTag          = "dpapi-v1"
	cryptProtectUIForbidden = 0x1
)

var (
	crypt32DLL             = syscall.NewLazyDLL("crypt32.dll")
	kernel32DLL            = syscall.NewLazyDLL("kernel32.dll")
	procCryptProtectData   = crypt32DLL.NewProc("CryptProtectData")
	procCryptUnprotectData = crypt32DLL.NewProc("CryptUnprotectData")
	procLocalFree          = kernel32DLL.NewProc("LocalFree")
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

type encryptedCredentialsEnvelope struct {
	Format string `json:"format"`
	Data   string `json:"data"`
}

func newDataBlob(d []byte) *dataBlob {
	if len(d) == 0 {
		return &dataBlob{}
	}
	return &dataBlob{
		cbData: uint32(len(d)),
		pbData: &d[0],
	}
}

func (b *dataBlob) copyBytes() []byte {
	if b.cbData == 0 || b.pbData == nil {
		return nil
	}
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, b.cbData))
	return out
}

func protectCredentialsData(plain []byte) ([]byte, error) {
	inBlob := newDataBlob(plain)
	var outBlob dataBlob

	r1, _, err := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(inBlob)),
		0,
		0,
		0,
		0,
		uintptr(cryptProtectUIForbidden),
		uintptr(unsafe.Pointer(&outBlob)),
	)
	runtime.KeepAlive(plain)
	if r1 == 0 {
		return nil, fmt.Errorf("Windows DPAPI CryptProtectData failed: %w", err)
	}
	if outBlob.pbData != nil {
		defer procLocalFree.Call(uintptr(unsafe.Pointer(outBlob.pbData)))
	}

	cipherBytes := outBlob.copyBytes()
	env := encryptedCredentialsEnvelope{
		Format: dpapiFormatTag,
		Data:   base64.StdEncoding.EncodeToString(cipherBytes),
	}
	return json.MarshalIndent(env, "", "  ")
}

func unprotectCredentialsData(raw []byte) ([]byte, bool, error) {
	var env encryptedCredentialsEnvelope
	if err := json.Unmarshal(raw, &env); err == nil && env.Format == dpapiFormatTag && env.Data != "" {
		cipherBytes, err := base64.StdEncoding.DecodeString(env.Data)
		if err != nil {
			return nil, false, fmt.Errorf("decoding encrypted credentials: %w", err)
		}
		inBlob := newDataBlob(cipherBytes)
		var outBlob dataBlob

		r1, _, callErr := procCryptUnprotectData.Call(
			uintptr(unsafe.Pointer(inBlob)),
			0,
			0,
			0,
			0,
			uintptr(cryptProtectUIForbidden),
			uintptr(unsafe.Pointer(&outBlob)),
		)
		runtime.KeepAlive(cipherBytes)
		if r1 == 0 {
			return nil, false, fmt.Errorf("Windows DPAPI CryptUnprotectData failed: %w", callErr)
		}
		if outBlob.pbData != nil {
			defer procLocalFree.Call(uintptr(unsafe.Pointer(outBlob.pbData)))
		}
		return outBlob.copyBytes(), false, nil
	}

	// Legacy plaintext JSON — caller can migrate it to DPAPI on next save.
	return raw, true, nil
}
