//go:build android

package dobbyvpn

/*
#include <jni.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <pthread.h>

static JavaVM *dobby_vm;
static jobject dobby_context;
static jclass dobby_bridge;
static char *dobby_jstring_utf8(JNIEnv *, jstring);
// The native activity can refresh its context while the snapshot poller is
// making a JNI call. Keep global-reference replacement and use under one
// lock; a deleted global reference must never be passed to Java.
static pthread_mutex_t dobby_bridge_lock = PTHREAD_MUTEX_INITIALIZER;

static JNIEnv *dobby_env(bool *attached) {
	pthread_mutex_lock(&dobby_bridge_lock);
	JavaVM *vm = dobby_vm;
	pthread_mutex_unlock(&dobby_bridge_lock);
	if (vm == NULL) return NULL;
	JNIEnv *env = NULL;
	jint status = (*vm)->GetEnv(vm, (void **)&env, JNI_VERSION_1_6);
	if (status == JNI_OK) return env;
	if (status != JNI_EDETACHED) return NULL;
	if ((*vm)->AttachCurrentThread(vm, &env, NULL) != JNI_OK) return NULL;
	if (attached != NULL) *attached = true;
	return env;
}

static void dobby_detach(bool attached) {
	if (!attached) return;
	pthread_mutex_lock(&dobby_bridge_lock);
	JavaVM *vm = dobby_vm;
	pthread_mutex_unlock(&dobby_bridge_lock);
	if (vm != NULL) (*vm)->DetachCurrentThread(vm);
}

static void dobby_clear_exception(JNIEnv *env) {
	if (env != NULL && (*env)->ExceptionCheck(env)) (*env)->ExceptionClear(env);
}

static void dobby_describe_exception(JNIEnv *env) {
	if (env != NULL && (*env)->ExceptionCheck(env)) {
		(*env)->ExceptionDescribe(env);
		(*env)->ExceptionClear(env);
	}
}

// Record a JNI boundary failure in the app-owned native diagnostic file before
// clearing the pending exception. Callers hold dobby_bridge_lock.
static void dobby_record_jni_failure(JNIEnv *env, const char *event) {
	if (env == NULL || dobby_bridge == NULL || dobby_context == NULL) {
		dobby_describe_exception(env);
		return;
	}
	jthrowable failure = NULL;
	if ((*env)->ExceptionCheck(env)) {
		failure = (*env)->ExceptionOccurred(env);
		(*env)->ExceptionClear(env);
	}
	if (failure == NULL) {
		jclass exceptionClass = (*env)->FindClass(env, "java/lang/IllegalStateException");
		if (exceptionClass != NULL) {
			jmethodID constructor = (*env)->GetMethodID(env, exceptionClass, "<init>", "(Ljava/lang/String;)V");
			jstring message = NULL;
			if (constructor != NULL && !(*env)->ExceptionCheck(env)) {
				message = (*env)->NewStringUTF(env, event == NULL ? "JNI bridge failed" : event);
			}
			if (constructor != NULL && message != NULL && !(*env)->ExceptionCheck(env)) {
				failure = (jthrowable)(*env)->NewObject(env, exceptionClass, constructor, message);
			}
			if (message != NULL) (*env)->DeleteLocalRef(env, message);
			(*env)->DeleteLocalRef(env, exceptionClass);
		}
	}
	if (failure == NULL || (*env)->ExceptionCheck(env)) {
		dobby_describe_exception(env);
		if (failure != NULL) {
			(*env)->Throw(env, failure);
			dobby_describe_exception(env);
			(*env)->DeleteLocalRef(env, failure);
		}
		return;
	}
	jmethodID method = (*env)->GetStaticMethodID(
		env, dobby_bridge, "recordNativeFailure",
		"(Landroid/content/Context;Ljava/lang/String;Ljava/lang/Throwable;)V"
	);
	if (method == NULL || (*env)->ExceptionCheck(env)) {
		dobby_describe_exception(env);
		(*env)->Throw(env, failure);
		dobby_describe_exception(env);
		(*env)->DeleteLocalRef(env, failure);
		return;
	}
	jstring eventValue = (*env)->NewStringUTF(env, event == NULL ? "jni.bridge_failed" : event);
	bool recorded = false;
	if (eventValue != NULL && !(*env)->ExceptionCheck(env)) {
		(*env)->CallStaticVoidMethod(env, dobby_bridge, method, dobby_context, eventValue, failure);
		recorded = !(*env)->ExceptionCheck(env);
	}
	if (!recorded) {
		dobby_describe_exception(env);
		(*env)->Throw(env, failure);
		dobby_describe_exception(env);
	}
	if (eventValue != NULL) (*env)->DeleteLocalRef(env, eventValue);
	(*env)->DeleteLocalRef(env, failure);
	dobby_clear_exception(env);
}

// FindClass on a thread attached from Go uses the system class loader on
// Android and may not see application classes. Resolve the bridge through the
// Context's loader instead, then retain only the global reference.
static jclass dobby_load_bridge(JNIEnv *env, jobject context) {
	if (env == NULL || context == NULL) return NULL;
	jclass contextClass = (*env)->GetObjectClass(env, context);
	if (contextClass == NULL) { dobby_describe_exception(env); return NULL; }
	jmethodID getClass = (*env)->GetMethodID(env, contextClass, "getClass", "()Ljava/lang/Class;");
	jobject runtimeClass = getClass == NULL ? NULL : (*env)->CallObjectMethod(env, context, getClass);
	if (runtimeClass == NULL) {
		dobby_describe_exception(env);
		(*env)->DeleteLocalRef(env, contextClass);
		return NULL;
	}
	jclass classClass = (*env)->GetObjectClass(env, runtimeClass);
	jmethodID getLoader = classClass == NULL ? NULL : (*env)->GetMethodID(
		env, classClass, "getClassLoader", "()Ljava/lang/ClassLoader;"
	);
	jobject loader = getLoader == NULL ? NULL : (*env)->CallObjectMethod(env, runtimeClass, getLoader);
	jclass bridge = NULL;
	if (loader != NULL) {
		jclass loaderClass = (*env)->GetObjectClass(env, loader);
		jmethodID loadClass = loaderClass == NULL ? NULL : (*env)->GetMethodID(
			env, loaderClass, "loadClass", "(Ljava/lang/String;)Ljava/lang/Class;"
		);
		jstring name = NULL;
		if (loadClass != NULL && !(*env)->ExceptionCheck(env)) {
			name = (*env)->NewStringUTF(env, "com.dobby.nativebridge.NativeVpnBridge");
		}
		if (loadClass != NULL && name != NULL) {
			bridge = (jclass)(*env)->CallObjectMethod(env, loader, loadClass, name);
		}
		if (name != NULL) (*env)->DeleteLocalRef(env, name);
		if (loaderClass != NULL) (*env)->DeleteLocalRef(env, loaderClass);
	}
	if (bridge == NULL) {
		// The direct lookup still works when this function is reached through a
		// Java native method, and is a useful fallback for unusual class loaders.
		dobby_describe_exception(env);
		bridge = (*env)->FindClass(env, "com/dobby/nativebridge/NativeVpnBridge");
	}
	jclass global = NULL;
	if (bridge != NULL) {
		global = (jclass)(*env)->NewGlobalRef(env, bridge);
		(*env)->DeleteLocalRef(env, bridge);
	}
	if (loader != NULL) (*env)->DeleteLocalRef(env, loader);
	if (classClass != NULL) (*env)->DeleteLocalRef(env, classClass);
	(*env)->DeleteLocalRef(env, runtimeClass);
	(*env)->DeleteLocalRef(env, contextClass);
	if (global == NULL || (*env)->ExceptionCheck(env)) dobby_describe_exception(env);
	return global;
}

static char *dobby_call_tunnel(const char *session, int64_t generation, const char *dns_servers_json, int32_t fd, int64_t timeout, bool acquire) {
	bool attached = false; JNIEnv *env = dobby_env(&attached);
	if (env == NULL) { dobby_detach(attached); return NULL; }
	pthread_mutex_lock(&dobby_bridge_lock);
	char *result = NULL;
	if (dobby_bridge != NULL) {
		jmethodID method = (*env)->GetStaticMethodID(env, dobby_bridge,
			acquire ? "acquireTunnel" : "releaseTunnel",
			acquire ? "(Ljava/lang/String;JLjava/lang/String;)Ljava/lang/String;" : "(Ljava/lang/String;JIJ)Ljava/lang/String;");
		jstring id = method == NULL ? NULL : (*env)->NewStringUTF(env, session == NULL ? "" : session);
		jstring dns_servers = method != NULL && acquire ? (*env)->NewStringUTF(env, dns_servers_json == NULL ? "" : dns_servers_json) : NULL;
		if (method != NULL && id != NULL && (!acquire || dns_servers != NULL) && !(*env)->ExceptionCheck(env)) {
			jstring response = acquire
				? (jstring)(*env)->CallStaticObjectMethod(env, dobby_bridge, method, id, (jlong)generation, dns_servers)
				: (jstring)(*env)->CallStaticObjectMethod(env, dobby_bridge, method, id, (jlong)generation, (jint)fd, (jlong)timeout);
			if (response != NULL && !(*env)->ExceptionCheck(env)) result = dobby_jstring_utf8(env, response);
			if (response != NULL) (*env)->DeleteLocalRef(env, response);
		}
		if (dns_servers != NULL) (*env)->DeleteLocalRef(env, dns_servers);
		if (id != NULL) (*env)->DeleteLocalRef(env, id);
		if (result == NULL || (*env)->ExceptionCheck(env)) dobby_record_jni_failure(env, "jni.tunnel_callback_failed");
	}
	pthread_mutex_unlock(&dobby_bridge_lock);
	dobby_detach(attached);
	return result;
}

// DNS calls may block until their deadline. A local reference pins the bridge
// while the global lock is released, allowing cancellation and socket hooks to
// run concurrently and preventing a context replacement from invalidating it.
static char *dobby_call_resolver(int operation, const char *session, int64_t generation,
 const char *revision, int64_t query, const char *host, int64_t timeout) {
	bool attached = false; JNIEnv *env = dobby_env(&attached);
	if (env == NULL) { dobby_detach(attached); return NULL; }
	pthread_mutex_lock(&dobby_bridge_lock);
	jclass bridge = dobby_bridge == NULL ? NULL : (jclass)(*env)->NewLocalRef(env, dobby_bridge);
	pthread_mutex_unlock(&dobby_bridge_lock);
	char *result = NULL;
	if (bridge != NULL) {
		const char *name = operation == 0 ? "underlyingNetwork" : operation == 1 ? "resolveUnderlying" : operation == 2 ? "cancelUnderlying" : "finishUnderlying";
		const char *signature = operation == 0 ? "(Ljava/lang/String;J)Ljava/lang/String;" :
			operation == 1 ? "(Ljava/lang/String;JLjava/lang/String;JLjava/lang/String;J)Ljava/lang/String;" : "(J)V";
		jmethodID method = (*env)->GetStaticMethodID(env, bridge, name, signature);
		jstring id = operation < 2 ? (*env)->NewStringUTF(env, session == NULL ? "" : session) : NULL;
		jstring version = operation == 1 ? (*env)->NewStringUTF(env, revision == NULL ? "" : revision) : NULL;
		jstring domain = operation == 1 ? (*env)->NewStringUTF(env, host == NULL ? "" : host) : NULL;
		if (method != NULL && !(*env)->ExceptionCheck(env)) {
			jstring response = NULL;
			if (operation == 0 && id != NULL) response = (jstring)(*env)->CallStaticObjectMethod(env, bridge, method, id, (jlong)generation);
			if (operation == 1 && id != NULL && version != NULL && domain != NULL) response = (jstring)(*env)->CallStaticObjectMethod(env, bridge, method, id, (jlong)generation, version, (jlong)query, domain, (jlong)timeout);
			if (operation >= 2) (*env)->CallStaticVoidMethod(env, bridge, method, (jlong)query);
			if (response != NULL && !(*env)->ExceptionCheck(env)) result = dobby_jstring_utf8(env, response);
			if (response != NULL) (*env)->DeleteLocalRef(env, response);
		}
		if (id != NULL) (*env)->DeleteLocalRef(env, id);
		if (version != NULL) (*env)->DeleteLocalRef(env, version);
		if (domain != NULL) (*env)->DeleteLocalRef(env, domain);
		(*env)->DeleteLocalRef(env, bridge);
	}
	if ((*env)->ExceptionCheck(env) || (operation < 2 && result == NULL)) {
		pthread_mutex_lock(&dobby_bridge_lock);
		dobby_record_jni_failure(env, "jni.underlying_resolver_failed");
		pthread_mutex_unlock(&dobby_bridge_lock);
	}
	dobby_detach(attached);
	return result;
}

static bool dobby_call_protect(const char *session, int64_t generation, int32_t fd) {
	bool attached = false; JNIEnv *env = dobby_env(&attached);
	if (env == NULL) { dobby_detach(attached); return false; }
	pthread_mutex_lock(&dobby_bridge_lock);
	if (dobby_bridge == NULL) {
		pthread_mutex_unlock(&dobby_bridge_lock);
		dobby_detach(attached);
		return false;
	}
	jmethodID method = (*env)->GetStaticMethodID(env, dobby_bridge, "protectSocket", "(Ljava/lang/String;JI)Z");
	if (method == NULL) {
		dobby_record_jni_failure(env, "jni.protect_socket_failed");
		pthread_mutex_unlock(&dobby_bridge_lock);
		dobby_detach(attached);
		return false;
	}
	jstring id = (*env)->NewStringUTF(env, session == NULL ? "" : session);
	if (id == NULL) {
		dobby_record_jni_failure(env, "jni.protect_socket_failed");
		pthread_mutex_unlock(&dobby_bridge_lock);
		dobby_detach(attached);
		return false;
	}
	jboolean result = (*env)->CallStaticBooleanMethod(env, dobby_bridge, method, id, (jlong)generation, (jint)fd);
	(*env)->DeleteLocalRef(env, id);
	if ((*env)->ExceptionCheck(env)) {
		dobby_record_jni_failure(env, "jni.protect_socket_failed");
		result = JNI_FALSE;
	}
	pthread_mutex_unlock(&dobby_bridge_lock);
	dobby_detach(attached);
	return result == JNI_TRUE;
}

static void dobby_call_publish(const char *session, int64_t generation, const char *state, const char *failure,
		int64_t logical, int64_t sequence, bool terminal, bool restorePending) {
	bool attached = false; JNIEnv *env = dobby_env(&attached);
	if (env == NULL) { dobby_detach(attached); return; }
	pthread_mutex_lock(&dobby_bridge_lock);
	if (dobby_bridge == NULL) {
		pthread_mutex_unlock(&dobby_bridge_lock);
		dobby_detach(attached);
		return;
	}
	jmethodID method = (*env)->GetStaticMethodID(env, dobby_bridge, "publishState", "(Ljava/lang/String;JLjava/lang/String;Ljava/lang/String;JJZZ)V");
	if (method == NULL) {
		dobby_record_jni_failure(env, "jni.publish_state_failed");
		pthread_mutex_unlock(&dobby_bridge_lock);
		dobby_detach(attached);
		return;
	}
	jstring id = (*env)->NewStringUTF(env, session == NULL ? "" : session);
	jstring stateValue = (*env)->NewStringUTF(env, state == NULL ? "" : state);
	jstring failureValue = (*env)->NewStringUTF(env, failure == NULL ? "" : failure);
	if (id == NULL || stateValue == NULL || failureValue == NULL) {
		if (id != NULL) (*env)->DeleteLocalRef(env, id);
		if (stateValue != NULL) (*env)->DeleteLocalRef(env, stateValue);
		if (failureValue != NULL) (*env)->DeleteLocalRef(env, failureValue);
		dobby_record_jni_failure(env, "jni.publish_state_failed");
		pthread_mutex_unlock(&dobby_bridge_lock);
		dobby_detach(attached);
		return;
	}
	(*env)->CallStaticVoidMethod(env, dobby_bridge, method, id, (jlong)generation, stateValue, failureValue,
			(jlong)logical, (jlong)sequence, (jboolean)terminal, (jboolean)restorePending);
	(*env)->DeleteLocalRef(env, id);
	(*env)->DeleteLocalRef(env, stateValue);
	(*env)->DeleteLocalRef(env, failureValue);
	if ((*env)->ExceptionCheck(env)) dobby_record_jni_failure(env, "jni.publish_state_failed");
	pthread_mutex_unlock(&dobby_bridge_lock);
	dobby_detach(attached);
}

static void dobby_set_android_context(uintptr_t vm, uintptr_t envPointer, uintptr_t context) {
	JNIEnv *env = (JNIEnv *)envPointer;
	if (vm == 0 || env == NULL || context == 0) return;
	pthread_mutex_lock(&dobby_bridge_lock);
	dobby_vm = (JavaVM *)vm;
	if (dobby_context != NULL) (*env)->DeleteGlobalRef(env, dobby_context);
	dobby_context = (*env)->NewGlobalRef(env, (jobject)context);
	if (dobby_context == NULL) dobby_record_jni_failure(env, "jni.context_attach_failed");
	if (dobby_bridge == NULL) {
		dobby_bridge = dobby_load_bridge(env, (jobject)context);
	}
	if (dobby_bridge == NULL) dobby_record_jni_failure(env, "jni.bridge_load_failed");
	pthread_mutex_unlock(&dobby_bridge_lock);
}

static uintptr_t dobby_vm_for_env(JNIEnv *env) {
	JavaVM *vm = NULL;
	if (env == NULL || (*env)->GetJavaVM(env, &vm) != JNI_OK || vm == NULL) return 0;
	return (uintptr_t)vm;
}

static char *dobby_jstring_utf8(JNIEnv *env, jstring value) {
	if (env == NULL || value == NULL) return NULL;
	const char *raw = (*env)->GetStringUTFChars(env, value, NULL);
	if (raw == NULL) return NULL;
	size_t length = strlen(raw);
	char *copy = (char *)malloc(length + 1);
	if (copy != NULL) memcpy(copy, raw, length + 1);
	(*env)->ReleaseStringUTFChars(env, value, raw);
	return copy;
}

static unsigned char *dobby_jbytearray_copy(JNIEnv *env, jbyteArray value, jint *length) {
	if (length != NULL) *length = 0;
	if (env == NULL || value == NULL) return NULL;
	jsize size = (*env)->GetArrayLength(env, value);
	if (size < 0) return NULL;
	unsigned char *copy = NULL;
	if (size > 0) {
		copy = (unsigned char *)malloc((size_t)size);
		if (copy == NULL) return NULL;
		(*env)->GetByteArrayRegion(env, value, 0, size, (jbyte *)copy);
		if ((*env)->ExceptionCheck(env)) {
			(*env)->ExceptionClear(env);
			free(copy);
			return NULL;
		}
	}
	if (length != NULL) *length = (jint)size;
	return copy;
}

static jstring dobby_new_jstring(JNIEnv *env, const char *value) {
	if (env == NULL || value == NULL) return NULL;
	return (*env)->NewStringUTF(env, value);
}
*/
import "C"

import (
	"context"
	"unsafe"

	"core/log"
	"core/sessionapi/mobilebinding"
)

type jniPlatformCallbacks struct{}

func (jniPlatformCallbacks) UnderlyingNetwork(sessionID string, generation int64) string {
	return nativeResolverCall(0, sessionID, generation, "", 0, "", 0)
}

func (jniPlatformCallbacks) ResolveUnderlying(sessionID string, generation int64, revision string, queryID int64, host string, timeoutMillis int64) string {
	return nativeResolverCall(1, sessionID, generation, revision, queryID, host, timeoutMillis)
}

func (jniPlatformCallbacks) CancelUnderlying(queryID int64) {
	C.dobby_call_resolver(2, nil, 0, nil, C.int64_t(queryID), nil, 0)
}

func (jniPlatformCallbacks) FinishUnderlying(queryID int64) {
	C.dobby_call_resolver(3, nil, 0, nil, C.int64_t(queryID), nil, 0)
}

func nativeResolverCall(operation int, session string, generation int64, revision string, query int64, host string, timeout int64) string {
	id, version, domain := C.CString(session), C.CString(revision), C.CString(host)
	defer C.free(unsafe.Pointer(id))
	defer C.free(unsafe.Pointer(version))
	defer C.free(unsafe.Pointer(domain))
	result := C.dobby_call_resolver(C.int(operation), id, C.int64_t(generation), version, C.int64_t(query), domain, C.int64_t(timeout))
	if result == nil {
		return `{"error":"JNI underlying resolver unavailable; see native diagnostics"}`
	}
	defer C.free(unsafe.Pointer(result))
	return C.GoString(result)
}

func (jniPlatformCallbacks) AcquireTunnel(sessionID string, generation int64, dnsServersJSON string) string {
	return nativeTunnelCall(sessionID, generation, dnsServersJSON, -1, 0, true)
}

func (jniPlatformCallbacks) ReleaseTunnel(sessionID string, generation int64, fd int32, timeoutMillis int64) string {
	return nativeTunnelCall(sessionID, generation, "", fd, timeoutMillis, false)
}

func nativeTunnelCall(sessionID string, generation int64, dnsServersJSON string, fd int32, timeoutMillis int64, acquire bool) string {
	value := C.CString(sessionID)
	defer C.free(unsafe.Pointer(value))
	dnsServers := C.CString(dnsServersJSON)
	defer C.free(unsafe.Pointer(dnsServers))
	result := C.dobby_call_tunnel(value, C.int64_t(generation), dnsServers, C.int32_t(fd), C.int64_t(timeoutMillis), C.bool(acquire))
	if result == nil {
		return `{"error":"JNI tunnel callback unavailable; see native diagnostics","cleanup_pending":true}`
	}
	defer C.free(unsafe.Pointer(result))
	return C.GoString(result)
}

func (jniPlatformCallbacks) ProtectSocket(sessionID string, generation int64, fd int32) bool {
	value := C.CString(sessionID)
	defer C.free(unsafe.Pointer(value))
	return bool(C.dobby_call_protect(value, C.int64_t(generation), C.int32_t(fd)))
}

func (p jniPlatformCallbacks) PublishState(sessionID string, generation int64, state string, failureCode string) {
	p.PublishForegroundState(sessionID, generation, state, failureCode, -1, -1, false, false)
}

func (jniPlatformCallbacks) PublishForegroundState(sessionID string, generation int64, state string, failureCode string,
	logical, sequence int64, terminal, restorePending bool,
) {
	id := C.CString(sessionID)
	stateValue := C.CString(state)
	failure := C.CString(failureCode)
	defer C.free(unsafe.Pointer(id))
	defer C.free(unsafe.Pointer(stateValue))
	defer C.free(unsafe.Pointer(failure))
	C.dobby_call_publish(id, C.int64_t(generation), stateValue, failure, C.int64_t(logical), C.int64_t(sequence),
		C.bool(terminal), C.bool(restorePending))
}

func setAndroidContext(vm, env, context uintptr) {
	C.dobby_set_android_context(C.uintptr_t(vm), C.uintptr_t(env), C.uintptr_t(context))
}

// installJNIPlatform is called once from the package initializer. The Java
// bridge is only a callback transport; it never receives configuration bytes.
func installJNIPlatform(binding *mobilebinding.Binding) {
	binding.SetPlatformCallbacks(jniPlatformCallbacks{})
}

// The instrumentation APK uses the same narrow binding as the production
// Android activity. These JNI entry points are intentionally data-only wrappers;
// they do not expose the manager or native descriptors to Java. The explicit
// diagnostic export is the only non-session payload crossing this boundary.

//export Java_com_dobby_nativebridge_NativeGoSession_initializeLogger
func Java_com_dobby_nativebridge_NativeGoSession_initializeLogger(
	env *C.JNIEnv, _ C.jclass, path C.jstring,
) C.jstring {
	if env == nil {
		return C.jstring(0)
	}
	return jniResult(env, initializeLogger(jniString(env, path)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_flushDiagnostics
func Java_com_dobby_nativebridge_NativeGoSession_flushDiagnostics(env *C.JNIEnv, _ C.jclass) C.jstring {
	if err := log.Flush(); err != nil {
		return jniResult(env, err.Error())
	}
	return jniResult(env, "")
}

//export Java_com_dobby_nativebridge_NativeGoSession_attachNative
func Java_com_dobby_nativebridge_NativeGoSession_attachNative(env *C.JNIEnv, _ C.jclass, context C.jobject, sourcePath C.jstring) C.jstring {
	if env == nil || unsafe.Pointer(context) == nil {
		return C.jstring(0)
	}
	setAndroidContext(uintptr(C.dobby_vm_for_env(env)), uintptr(unsafe.Pointer(env)), uintptr(unsafe.Pointer(context)))
	if err := mobileSessions.AttachFileSourceStore(jniString(env, sourcePath)); err != nil {
		return jniResult(env, err.Error())
	}
	return jniResult(env, "")
}

func jniString(env *C.JNIEnv, value C.jstring) string {
	copy := C.dobby_jstring_utf8(env, value)
	if copy == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(copy))
	return C.GoString(copy)
}

func jniBytes(env *C.JNIEnv, value C.jbyteArray) []byte {
	var length C.jint
	copy := C.dobby_jbytearray_copy(env, value, &length)
	if copy == nil || length <= 0 {
		if copy != nil {
			C.free(unsafe.Pointer(copy))
		}
		return nil
	}
	defer C.free(unsafe.Pointer(copy))
	return C.GoBytes(unsafe.Pointer(copy), C.int(length))
}

func jniResult(env *C.JNIEnv, value string) C.jstring {
	copy := C.CString(value)
	defer C.free(unsafe.Pointer(copy))
	return C.dobby_new_jstring(env, copy)
}

//export Java_com_dobby_nativebridge_NativeGoSession_parseImportLink
func Java_com_dobby_nativebridge_NativeGoSession_parseImportLink(
	env *C.JNIEnv, _ C.jclass, value C.jstring,
) C.jstring {
	return jniResult(env, mobilebinding.ParseImportLink(jniString(env, value)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_configure
func Java_com_dobby_nativebridge_NativeGoSession_configure(
	env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, raw C.jbyteArray,
) C.jstring {
	return jniResult(env, mobileSessions.Configure(jniString(env, session), int64(sequence), jniBytes(env, raw)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_configureSubscription
func Java_com_dobby_nativebridge_NativeGoSession_configureSubscription(
	env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, raw C.jbyteArray,
) C.jstring {
	return jniResult(env, mobileSessions.ConfigureSubscription(jniString(env, session), int64(sequence), jniBytes(env, raw)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_subscriptionPathChanged
func Java_com_dobby_nativebridge_NativeGoSession_subscriptionPathChanged(env *C.JNIEnv, _ C.jclass) {
	mobileSessions.SubscriptionPathChanged()
}

//export Java_com_dobby_nativebridge_NativeGoSession_refreshSubscription
func Java_com_dobby_nativebridge_NativeGoSession_refreshSubscription(
	env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, digest C.jstring,
) C.jstring {
	return jniResult(env, mobileSessions.RefreshSubscription(jniString(env, session), int64(sequence), jniString(env, digest)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_beginSubscriptionOperation
func Java_com_dobby_nativebridge_NativeGoSession_beginSubscriptionOperation(
	env *C.JNIEnv, _ C.jclass, session C.jstring, operation C.jlong,
) C.jboolean {
	if mobileSessions.BeginSubscriptionOperation(jniString(env, session), int64(operation)) {
		return C.JNI_TRUE
	}
	return C.JNI_FALSE
}

//export Java_com_dobby_nativebridge_NativeGoSession_endSubscriptionOperation
func Java_com_dobby_nativebridge_NativeGoSession_endSubscriptionOperation(
	env *C.JNIEnv, _ C.jclass, session C.jstring, operation C.jlong,
) {
	mobileSessions.EndSubscriptionOperation(jniString(env, session), int64(operation))
}

//export Java_com_dobby_nativebridge_NativeGoSession_configureSubscriptionForOperation
func Java_com_dobby_nativebridge_NativeGoSession_configureSubscriptionForOperation(
	env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, operation C.jlong, raw C.jbyteArray,
) C.jstring {
	return jniResult(env, mobileSessions.ConfigureSubscriptionForOperation(
		jniString(env, session), int64(sequence), int64(operation), jniBytes(env, raw),
	))
}

//export Java_com_dobby_nativebridge_NativeGoSession_refreshSubscriptionForOperation
func Java_com_dobby_nativebridge_NativeGoSession_refreshSubscriptionForOperation(
	env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, operation C.jlong, digest C.jstring,
) C.jstring {
	return jniResult(env, mobileSessions.RefreshSubscriptionForOperation(
		jniString(env, session), int64(sequence), int64(operation), jniString(env, digest),
	))
}

//export Java_com_dobby_nativebridge_NativeGoSession_configureSavedSource
func Java_com_dobby_nativebridge_NativeGoSession_configureSavedSource(env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, raw C.jbyteArray) C.jstring {
	return jniResult(env, mobileSessions.ConfigureSavedSource(jniString(env, session), int64(sequence), jniBytes(env, raw)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_startSelection
func Java_com_dobby_nativebridge_NativeGoSession_startSelection(
	env *C.JNIEnv, _ C.jclass, session C.jstring, sequence C.jlong, mode C.jstring, index C.jint, digest C.jstring, replace C.jboolean,
) C.jstring {
	return jniResult(env, mobileSessions.StartSelection(jniString(env, session), int64(sequence), jniString(env, mode), int32(index), jniString(env, digest), replace != 0))
}

//export Java_com_dobby_nativebridge_NativeGoSession_stop
func Java_com_dobby_nativebridge_NativeGoSession_stop(
	env *C.JNIEnv, _ C.jclass, session C.jstring, generation C.jlong, activation C.jstring,
) C.jstring {
	id := jniString(env, session)
	owner := jniString(env, activation)
	if owner == "" {
		return jniResult(env, mobileSessions.Stop(id, int64(generation)))
	}
	return jniResult(env, mobileSessions.StopActivation(id, int64(generation), owner))
}

//export Java_com_dobby_nativebridge_NativeGoSession_snapshot
func Java_com_dobby_nativebridge_NativeGoSession_snapshot(
	env *C.JNIEnv, _ C.jclass, session C.jstring,
) C.jstring {
	return jniResult(env, mobileSessions.Snapshot(jniString(env, session)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_stopAndWait
func Java_com_dobby_nativebridge_NativeGoSession_stopAndWait(env *C.JNIEnv, _ C.jclass) C.jstring {
	if err := mobileSessions.StopAndWait(context.Background()); err != nil {
		return jniResult(env, err.Error())
	}
	return jniResult(env, "")
}

//export Java_com_dobby_nativebridge_NativeGoSession_resume
func Java_com_dobby_nativebridge_NativeGoSession_resume(env *C.JNIEnv, _ C.jclass) C.jstring {
	if err := mobileSessions.Resume(); err != nil {
		return jniResult(env, err.Error())
	}
	return jniResult(env, "")
}

//export Java_com_dobby_nativebridge_NativeGoSession_restore
func Java_com_dobby_nativebridge_NativeGoSession_restore(env *C.JNIEnv, _ C.jclass, onlyPreviouslyEnabled C.jboolean) C.jstring {
	return jniResult(env, mobileSessions.RestoreAndroid(onlyPreviouslyEnabled != 0))
}

//export Java_com_dobby_nativebridge_NativeGoSession_preparePackageRestore
func Java_com_dobby_nativebridge_NativeGoSession_preparePackageRestore(env *C.JNIEnv, _ C.jclass) C.jstring {
	return jniResult(env, mobileSessions.PreparePackageRestore())
}

//export Java_com_dobby_nativebridge_NativeGoSession_restorePackageUpdate
func Java_com_dobby_nativebridge_NativeGoSession_restorePackageUpdate(env *C.JNIEnv, _ C.jclass, generation C.jlong, ready C.jboolean) C.jstring {
	return jniResult(env, mobileSessions.RestorePackageUpdate(uint64(generation), ready != 0))
}

//export Java_com_dobby_nativebridge_NativeGoSession_prepareLogUpload
func Java_com_dobby_nativebridge_NativeGoSession_prepareLogUpload(env *C.JNIEnv, _ C.jclass, session C.jstring, digest C.jstring, archiveBytes C.jlong) C.jstring {
	return jniResult(env, mobileSessions.PrepareLogUpload(jniString(env, session), jniString(env, digest), int64(archiveBytes)))
}

//export Java_com_dobby_nativebridge_NativeGoSession_appendServiceDiagnostic
func Java_com_dobby_nativebridge_NativeGoSession_appendServiceDiagnostic(env *C.JNIEnv, _ C.jclass, path C.jstring, record C.jstring) C.jstring {
	err := AppendAndroidRecord(jniString(env, path), jniString(env, record))
	if err != nil {
		return jniResult(env, err.Error())
	}
	return jniResult(env, "")
}
