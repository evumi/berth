package cli

import (
	"bytes"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

func privateDir(string) error { return nil }

var protectedHeader = []byte("berth-dpapi-v1\n")

// DPAPI binds ciphertext to the current Windows user, including in custom directories.
func seal(b []byte) ([]byte, error) {
	in := windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append(append([]byte{}, protectedHeader...), unsafe.Slice(out.Data, out.Size)...), nil
}

func unseal(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, protectedHeader) || len(b) == len(protectedHeader) {
		return nil, errors.New("invalid encrypted credential file")
	}
	b = b[len(protectedHeader):]
	in := windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append([]byte{}, unsafe.Slice(out.Data, out.Size)...), nil
}
