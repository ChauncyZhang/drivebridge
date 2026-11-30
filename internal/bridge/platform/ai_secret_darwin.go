//go:build darwin && cgo

package platform

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation -framework Foundation -framework LocalAuthentication
#include <Security/Security.h>
#include <stdlib.h>
#include <string.h>
OSStatus aiRead(const char *ref,void **out,long *length);
OSStatus aiWrite(const char *ref,const void *value,long length);
OSStatus aiDelete(const char *ref);
*/
import "C"

import (
	"context"
	"unsafe"
)

func loadAISecret(ctx context.Context, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := C.CString(ref)
	defer C.free(unsafe.Pointer(name))
	var ptr unsafe.Pointer
	var length C.long
	status := C.aiRead(name, &ptr, &length)
	if status == C.errSecItemNotFound {
		return nil, ErrAISecretMissing
	}
	if status != C.errSecSuccess {
		return nil, ErrAISecretUnavailable
	}
	defer C.free(ptr)
	defer C.memset(ptr, 0, C.size_t(length))
	return C.GoBytes(ptr, C.int(length)), nil
}
func saveAISecret(ctx context.Context, ref string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := C.CString(ref)
	defer C.free(unsafe.Pointer(name))
	if C.aiWrite(name, unsafe.Pointer(&value[0]), C.long(len(value))) != C.errSecSuccess {
		return ErrAISecretUnavailable
	}
	return nil
}
func deleteAISecret(ctx context.Context, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := C.CString(ref)
	defer C.free(unsafe.Pointer(name))
	status := C.aiDelete(name)
	if status != C.errSecSuccess && status != C.errSecItemNotFound {
		return ErrAISecretUnavailable
	}
	return nil
}
