//go:build darwin && cgo

#include <Security/Security.h>
#import <LocalAuthentication/LocalAuthentication.h>
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>
#include <string.h>

static CFMutableDictionaryRef aiQuery(const char *ref) {
    CFMutableDictionaryRef q=CFDictionaryCreateMutable(NULL,0,&kCFTypeDictionaryKeyCallBacks,&kCFTypeDictionaryValueCallBacks);
    CFStringRef account=CFStringCreateWithCString(NULL,ref,kCFStringEncodingUTF8);
    CFDictionarySetValue(q,kSecClass,kSecClassGenericPassword);
    CFDictionarySetValue(q,kSecAttrService,CFSTR("DriveBridge.AI"));
    CFDictionarySetValue(q,kSecAttrAccount,account);
    CFDictionarySetValue(q,kSecAttrSynchronizable,kCFBooleanFalse);
    LAContext *authentication=[[LAContext alloc] init];
    authentication.interactionNotAllowed=YES;
    CFDictionarySetValue(q,kSecUseAuthenticationContext,authentication);
    [authentication release];
    CFRelease(account);return q;
}
OSStatus aiRead(const char *ref,void **out,long *length) {
    CFMutableDictionaryRef q=aiQuery(ref);
    CFDictionarySetValue(q,kSecReturnData,kCFBooleanTrue);
    CFDictionarySetValue(q,kSecMatchLimit,kSecMatchLimitOne);
    CFTypeRef result=NULL;OSStatus status=SecItemCopyMatching(q,&result);CFRelease(q);
    if(status!=errSecSuccess)return status;
    if(CFGetTypeID(result)!=CFDataGetTypeID()){CFRelease(result);return errSecDecode;}
    CFDataRef data=(CFDataRef)result;*length=CFDataGetLength(data);
    if(*length<=0||*length>2560){CFRelease(result);return errSecDecode;}
    *out=malloc(*length);if(!*out){CFRelease(result);return errSecAllocate;}
    memcpy(*out,CFDataGetBytePtr(data),*length);CFRelease(result);return errSecSuccess;
}
OSStatus aiWrite(const char *ref,const void *value,long length) {
    CFMutableDictionaryRef q=aiQuery(ref);
    CFDataRef data=CFDataCreate(NULL,(const UInt8 *)value,length);
    CFMutableDictionaryRef update=CFDictionaryCreateMutable(NULL,0,&kCFTypeDictionaryKeyCallBacks,&kCFTypeDictionaryValueCallBacks);
    CFDictionarySetValue(update,kSecValueData,data);
    OSStatus status=SecItemUpdate(q,update);
    if(status==errSecItemNotFound){CFDictionarySetValue(q,kSecValueData,data);status=SecItemAdd(q,NULL);}
    CFRelease(update);CFRelease(data);CFRelease(q);return status;
}
OSStatus aiDelete(const char *ref) {
    CFMutableDictionaryRef q=aiQuery(ref);OSStatus status=SecItemDelete(q);CFRelease(q);return status;
}
