//go:build windows

package platform

import (
	"context"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var aiCredDLL = windows.NewLazySystemDLL("advapi32.dll")
var aiCredRead = aiCredDLL.NewProc("CredReadW")
var aiCredWrite = aiCredDLL.NewProc("CredWriteW")
var aiCredDelete = aiCredDLL.NewProc("CredDeleteW")
var aiCredFree = aiCredDLL.NewProc("CredFree")

type aiCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

func loadAISecret(ctx context.Context, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString("DriveBridge.AI/" + ref)
	if err != nil {
		return nil, ErrAISecretUnavailable
	}
	var credential *aiCredential
	ok, _, callErr := aiCredRead.Call(uintptr(unsafe.Pointer(name)), 1, 0, uintptr(unsafe.Pointer(&credential)))
	if ok == 0 {
		if callErr == windows.ERROR_NOT_FOUND {
			return nil, ErrAISecretMissing
		}
		return nil, ErrAISecretUnavailable
	}
	defer aiCredFree.Call(uintptr(unsafe.Pointer(credential)))
	if credential.CredentialBlobSize == 0 || credential.CredentialBlobSize > 2560 || credential.CredentialBlob == nil {
		return nil, ErrAISecretUnavailable
	}
	return append([]byte(nil), unsafe.Slice(credential.CredentialBlob, credential.CredentialBlobSize)...), nil
}
func saveAISecret(ctx context.Context, ref string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString("DriveBridge.AI/" + ref)
	if err != nil {
		return ErrAISecretUnavailable
	}
	c := aiCredential{Type: 1, TargetName: name, CredentialBlobSize: uint32(len(value)), CredentialBlob: &value[0], Persist: 2}
	ok, _, _ := aiCredWrite.Call(uintptr(unsafe.Pointer(&c)), 0)
	runtime.KeepAlive(value)
	if ok == 0 {
		return ErrAISecretUnavailable
	}
	return nil
}
func deleteAISecret(ctx context.Context, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString("DriveBridge.AI/" + ref)
	if err != nil {
		return ErrAISecretUnavailable
	}
	ok, _, callErr := aiCredDelete.Call(uintptr(unsafe.Pointer(name)), 1, 0)
	if ok == 0 && callErr != windows.ERROR_NOT_FOUND {
		return ErrAISecretUnavailable
	}
	return nil
}
