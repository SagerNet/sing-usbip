//go:build cgo && (!ios || with_ios_usbhost)

#import "usbhost_darwin.h"
#import "usbhost_darwin_internal.h"

#import <IOKit/IOKitLib.h>
#import <dispatch/dispatch.h>
#import <os/lock.h>
#import <signal.h>
#import <stdlib.h>
#import <string.h>

#if TARGET_OS_OSX
#import <IOUSBHost/IOUSBHost.h>

#define BOX_USBHOST_CLASS(name) name
#define box_usbhost_control_timeout() IOUSBHostDefaultControlCompletionTimeout

static bool box_usbhost_load(char **error_out) {
	return true;
}
#else
#import "iousbhost_sdk.h"

#import <dlfcn.h>
#import <objc/runtime.h>

#define BOX_USBHOST_CLASS(name) ((Class)objc_getClass(#name))

static void *box_usbhost_handle;
static const char *box_usbhost_load_error;
static NSTimeInterval box_usbhost_default_control_timeout;

static bool box_usbhost_load(char **error_out) {
	static dispatch_once_t once;
	dispatch_once(&once, ^{
		box_usbhost_handle = dlopen("/System/Library/PrivateFrameworks/IOUSBHost.framework/IOUSBHost", RTLD_NOW);
		if (box_usbhost_handle == NULL) {
			box_usbhost_load_error = strdup(dlerror());
			return;
		}
		const NSTimeInterval *timeout = dlsym(box_usbhost_handle, "IOUSBHostDefaultControlCompletionTimeout");
		box_usbhost_default_control_timeout = timeout != NULL ? *timeout : 5;
	});
	if (box_usbhost_handle == NULL) {
		box_set_error_string(error_out, [NSString stringWithFormat:@"load IOUSBHost: %s", box_usbhost_load_error]);
		return false;
	}
	return true;
}

static NSTimeInterval box_usbhost_control_timeout(void) {
	return box_usbhost_default_control_timeout;
}

// AppleUSBHostDeviceUserClient (IOServiceOpen type 1) selector 12,
// ReEnumerateDevice: the capture option terminates every driver of the device
// and its interfaces, the release option resets the device so system drivers
// match again. Both require euid 0. Capture through IOUSBHostObjectInit-
// OptionsDeviceCapture is rejected by the iOS kernel.
enum {
	box_usbhost_legacy_user_client_type = 1,
	box_usbhost_legacy_reenumerate_selector = 12,
	box_usbhost_reenumerate_capture = 0x40000000,
	box_usbhost_reenumerate_release = 0x20000000,
};

static kern_return_t box_usbhost_reenumerate(io_service_t service, uint64_t options) {
	io_connect_t connect = IO_OBJECT_NULL;
	kern_return_t kr = IOServiceOpen(service, mach_task_self(), box_usbhost_legacy_user_client_type, &connect);
	if (kr != KERN_SUCCESS) {
		return kr;
	}
	kr = IOConnectCallScalarMethod(connect, box_usbhost_legacy_reenumerate_selector, &options, 1, NULL, NULL);
	IOServiceClose(connect);
	return kr;
}
#endif

@interface BoxUSBHostDevice : NSObject {
	os_unfair_lock _stateLock;
}
@property(nonatomic, strong) IOUSBHostDevice *device;
@property(nonatomic, strong) NSMutableArray<IOUSBHostInterface *> *interfaces;
@property(nonatomic, strong) NSMutableDictionary<NSNumber *, IOUSBHostPipe *> *pipes;
@property(nonatomic, assign) io_service_t capturedService;
- (void)withStateLock:(NS_NOESCAPE void (^)(void))block;
@end

@implementation BoxUSBHostDevice
- (instancetype)init {
	self = [super init];
	if (self != nil) {
		_stateLock = OS_UNFAIR_LOCK_INIT;
	}
	return self;
}
- (void)withStateLock:(NS_NOESCAPE void (^)(void))block {
	os_unfair_lock_lock(&_stateLock);
	block();
	os_unfair_lock_unlock(&_stateLock);
}
@end

struct box_usbhost_device {
	void *object;
};

struct box_usbhost_device_watcher {
	IONotificationPortRef port;
	io_iterator_t matched;
	io_iterator_t terminated;
	void *queue;
	uintptr_t ref;
};

static BoxUSBHostDevice *box_device(box_usbhost_device_t *device) {
	return device == NULL ? nil : (__bridge BoxUSBHostDevice *)device->object;
}

void box_set_error_string(char **error_out, NSString *message) {
	if (error_out == NULL || *error_out != NULL) {
		return;
	}
	const char *utf8 = message.UTF8String;
	*error_out = strdup(utf8 != NULL ? utf8 : "unknown error");
}

void box_set_error_from_nserror(char **error_out, NSString *prefix, NSError *error) {
	if (error == nil) {
		box_set_error_string(error_out, prefix);
		return;
	}
	NSString *description = error.localizedDescription ?: error.description;
	if (error.localizedFailureReason != nil) {
		description = [NSString stringWithFormat:@"%@ %@", description, error.localizedFailureReason];
	}
	box_set_error_string(error_out, [NSString stringWithFormat:@"%@: %@ (%@ 0x%x)", prefix, description, error.domain, (uint32_t)error.code]);
}

void box_usbhost_free_error(char *error) {
	free(error);
}

// box_usbhost_drain_and_release_queue empties any blocks already enqueued or
// executing on the serial dispatch queue referenced by *queue_slot and releases
// the CFBridgingRetain reference. The caller MUST first stop the producer of
// new callbacks (IONotificationPortDestroy, [IOUSBHostControllerInterface
// destroy], ...) so the drain converges; otherwise new blocks could keep
// arriving. After this returns, the Go-side cgo.Handle paired with the
// callbacks is safe to Delete.
void box_usbhost_drain_and_release_queue(void **queue_slot) {
	if (queue_slot == NULL || *queue_slot == NULL) {
		return;
	}
	dispatch_queue_t queue = (__bridge dispatch_queue_t)*queue_slot;
	dispatch_sync(queue, ^{
	});
	CFRelease(*queue_slot);
	*queue_slot = NULL;
}

static CFMutableDictionaryRef box_usbhost_device_matching_dictionary(void) {
	return [BOX_USBHOST_CLASS(IOUSBHostDevice) createMatchingDictionaryWithVendorID:nil
	                                                  productID:nil
	                                                  bcdDevice:nil
	                                                deviceClass:nil
	                                             deviceSubclass:nil
	                                             deviceProtocol:nil
	                                                      speed:nil
	                                             productIDArray:nil];
}

static void box_usbhost_device_watcher_drain(io_iterator_t iterator) {
	io_service_t service = IO_OBJECT_NULL;
	while ((service = IOIteratorNext(iterator)) != IO_OBJECT_NULL) {
		IOObjectRelease(service);
	}
}

static void box_usbhost_device_watcher_callback(void *refcon, io_iterator_t iterator) {
	box_usbhost_device_watcher_drain(iterator);
	box_usbip_darwin_usb_event((uintptr_t)refcon);
}

static uint32_t box_number_property(io_service_t service, NSString *key) {
	CFTypeRef value = IORegistryEntryCreateCFProperty(service, (__bridge CFStringRef)key, kCFAllocatorDefault, 0);
	if (value == NULL) {
		return 0;
	}
	uint32_t result = 0;
	if (CFGetTypeID(value) == CFNumberGetTypeID()) {
		CFNumberGetValue((CFNumberRef)value, kCFNumberSInt32Type, &result);
	}
	CFRelease(value);
	return result;
}

static void box_string_property(io_service_t service, NSString *key, char *dst, size_t dst_len) {
	if (dst_len == 0) {
		return;
	}
	dst[0] = 0;
	CFTypeRef value = IORegistryEntryCreateCFProperty(service, (__bridge CFStringRef)key, kCFAllocatorDefault, 0);
	if (value == NULL) {
		return;
	}
	if (CFGetTypeID(value) == CFStringGetTypeID()) {
		CFStringGetCString((CFStringRef)value, dst, dst_len, kCFStringEncodingUTF8);
	}
	CFRelease(value);
}

static uint32_t box_usbip_speed(uint32_t apple_speed) {
	switch (apple_speed) {
	case kIOUSBHostConnectionSpeedLow:
		return 1;
	case kIOUSBHostConnectionSpeedFull:
		return 2;
	case kIOUSBHostConnectionSpeedHigh:
		return 3;
	case kIOUSBHostConnectionSpeedSuper:
		return 5;
	case kIOUSBHostConnectionSpeedSuperPlus:
	case kIOUSBHostConnectionSpeedSuperPlusBy2:
		return 6;
	default:
		return 0;
	}
}

static void box_fill_busid(box_usbhost_device_info_t *info) {
#if TARGET_OS_OSX
	snprintf(info->busid, sizeof(info->busid), "mac-%08x", info->location_id);
#else
	snprintf(info->busid, sizeof(info->busid), "ios-%08x", info->location_id);
#endif
}

static void box_fill_path(io_service_t service, box_usbhost_device_info_t *info) {
	io_string_t path;
	kern_return_t kr = IORegistryEntryGetPath(service, kIOServicePlane, path);
	if (kr == KERN_SUCCESS) {
		snprintf(info->path, sizeof(info->path), "IOService:%s", path);
	}
}

static void box_fill_registry_interfaces(io_service_t service, box_usbhost_device_info_t *info) {
	io_iterator_t iterator = IO_OBJECT_NULL;
	if (IORegistryEntryGetChildIterator(service, kIOServicePlane, &iterator) != KERN_SUCCESS) {
		return;
	}
	uint8_t numbers[BOX_USBHOST_MAX_INTERFACES];
	io_service_t child = IO_OBJECT_NULL;
	while ((child = IOIteratorNext(iterator)) != IO_OBJECT_NULL) {
		if (IOObjectConformsTo(child, "IOUSBHostInterface") && info->interface_count < BOX_USBHOST_MAX_INTERFACES) {
			uint8_t number = (uint8_t)box_number_property(child, @kUSBHostMatchingPropertyInterfaceNumber);
			size_t index = info->interface_count;
			while (index > 0 && numbers[index - 1] > number) {
				numbers[index] = numbers[index - 1];
				info->interfaces[index] = info->interfaces[index - 1];
				index--;
			}
			numbers[index] = number;
			info->interfaces[index] = (box_usbhost_interface_info_t){
				.class_id = (uint8_t)box_number_property(child, @kUSBHostMatchingPropertyInterfaceClass),
				.subclass_id = (uint8_t)box_number_property(child, @kUSBHostMatchingPropertyInterfaceSubClass),
				.protocol_id = (uint8_t)box_number_property(child, @kUSBHostMatchingPropertyInterfaceProtocol),
			};
			info->interface_count++;
		}
		IOObjectRelease(child);
	}
	IOObjectRelease(iterator);
}

static void box_fill_registry_info(io_service_t service, box_usbhost_device_info_t *info) {
	memset(info, 0, sizeof(*info));
	uint64_t registry_id = 0;
	IORegistryEntryGetRegistryEntryID(service, &registry_id);
	info->registry_id = registry_id;
	info->location_id = box_number_property(service, @kUSBHostPropertyLocationID);
	info->busnum = (info->location_id >> 24) & 0xff;
	if (info->busnum == 0) {
		info->busnum = 1;
	}
	info->devnum = box_number_property(service, @kUSBHostDevicePropertyAddress);
	if (info->devnum == 0) {
		info->devnum = (uint32_t)(registry_id & 0xffff);
	}
	info->speed = box_usbip_speed(box_number_property(service, @kUSBHostMatchingPropertySpeed));
	info->vendor_id = (uint16_t)box_number_property(service, @kUSBHostMatchingPropertyVendorID);
	info->product_id = (uint16_t)box_number_property(service, @kUSBHostMatchingPropertyProductID);
	info->bcd_device = (uint16_t)box_number_property(service, @kUSBHostMatchingPropertyDeviceReleaseNumber);
	info->class_id = (uint8_t)box_number_property(service, @kUSBHostMatchingPropertyDeviceClass);
	info->subclass_id = (uint8_t)box_number_property(service, @kUSBHostMatchingPropertyDeviceSubClass);
	info->protocol_id = (uint8_t)box_number_property(service, @kUSBHostMatchingPropertyDeviceProtocol);
	info->configuration_value = (uint8_t)box_number_property(service, @kUSBHostDevicePropertyCurrentConfiguration);
	info->num_configurations = (uint8_t)box_number_property(service, @kUSBHostDevicePropertyNumConfigs);
	box_string_property(service, @kUSBHostDevicePropertySerialNumberString, info->serial, sizeof(info->serial));
	box_string_property(service, @kUSBHostDevicePropertyProductString, info->product, sizeof(info->product));
	box_fill_busid(info);
	box_fill_path(service, info);
	box_fill_registry_interfaces(service, info);
}

static void box_fill_interface_info_from_descriptor(box_usbhost_device_info_t *info, const IOUSBInterfaceDescriptor *descriptor) {
	if (descriptor == NULL || info->interface_count >= BOX_USBHOST_MAX_INTERFACES) {
		return;
	}
	box_usbhost_interface_info_t *iface = &info->interfaces[info->interface_count++];
	iface->class_id = descriptor->bInterfaceClass;
	iface->subclass_id = descriptor->bInterfaceSubClass;
	iface->protocol_id = descriptor->bInterfaceProtocol;
}

static void box_fill_info_from_device(BoxUSBHostDevice *box, box_usbhost_device_info_t *info) {
	if (box.device == nil || info == NULL) {
		return;
	}
	NSError *error = nil;
	NSUInteger descriptor_length = kIOUSBDescriptorSizeDevice;
	const IOUSBDeviceDescriptor *device_descriptor = (const IOUSBDeviceDescriptor *)[box.device descriptorWithType:kIOUSBDescriptorTypeDevice
	                                                                                                        length:&descriptor_length
	                                                                                                         index:0
	                                                                                                    languageID:0
	                                                                                                         error:&error];
	if (device_descriptor != NULL) {
		info->vendor_id = USBToHost16(device_descriptor->idVendor);
		info->product_id = USBToHost16(device_descriptor->idProduct);
		info->bcd_device = USBToHost16(device_descriptor->bcdDevice);
		info->class_id = device_descriptor->bDeviceClass;
		info->subclass_id = device_descriptor->bDeviceSubClass;
		info->protocol_id = device_descriptor->bDeviceProtocol;
		info->num_configurations = device_descriptor->bNumConfigurations;
	}
	info->devnum = (uint32_t)box.device.deviceAddress;
	info->interface_count = 0;
	for (IOUSBHostInterface *interface in box.interfaces) {
		box_fill_interface_info_from_descriptor(info, interface.interfaceDescriptor);
	}
}

static BOOL box_interface_is_open(BoxUSBHostDevice *box, io_service_t service) {
	for (IOUSBHostInterface *interface in box.interfaces) {
		if (IOObjectIsEqualTo(interface.ioService, service)) {
			return YES;
		}
	}
	return NO;
}

// Opening is exclusive, and a transfer in progress keeps its interface open.
static void box_load_interfaces(BoxUSBHostDevice *box) {
	io_iterator_t iterator = IO_OBJECT_NULL;
	kern_return_t kr = IORegistryEntryGetChildIterator(box.device.ioService, kIOServicePlane, &iterator);
	if (kr != KERN_SUCCESS) {
		return;
	}
	io_service_t child = IO_OBJECT_NULL;
	while ((child = IOIteratorNext(iterator)) != IO_OBJECT_NULL) {
		if (!IOObjectConformsTo(child, "IOUSBHostInterface") || box_interface_is_open(box, child)) {
			IOObjectRelease(child);
			continue;
		}
		NSError *error = nil;
		IOUSBHostInterface *interface = [[BOX_USBHOST_CLASS(IOUSBHostInterface) alloc] initWithIOService:child
		                                                                      options:IOUSBHostObjectInitOptionsNone
		                                                                        queue:nil
		                                                                        error:&error
		                                                              interestHandler:nil];
		if (interface != nil) {
			[box.interfaces addObject:interface];
		}
		IOObjectRelease(child);
	}
	IOObjectRelease(iterator);
}

static IOUSBHostPipe *box_find_pipe_for_endpoint(BoxUSBHostDevice *box, uint8_t endpoint) {
	for (IOUSBHostInterface *interface in box.interfaces) {
		NSError *error = nil;
		IOUSBHostPipe *pipe = [interface copyPipeWithAddress:endpoint error:&error];
		if (pipe != nil) {
			return pipe;
		}
	}
	return nil;
}

static IOUSBHostPipe *box_pipe_for_endpoint(BoxUSBHostDevice *box, uint8_t endpoint) {
	__block IOUSBHostPipe *result = nil;
	[box withStateLock:^{
		NSNumber *key = @(endpoint);
		IOUSBHostPipe *cached = box.pipes[key];
		if (cached != nil) {
			result = cached;
			return;
		}
		IOUSBHostPipe *pipe = box_find_pipe_for_endpoint(box, endpoint);
		if (pipe == nil) {
			box_load_interfaces(box);
			pipe = box_find_pipe_for_endpoint(box, endpoint);
		}
		if (pipe != nil) {
			box.pipes[key] = pipe;
		}
		result = pipe;
	}];
	return result;
}

static IOUSBHostInterface *box_interface_for_number(BoxUSBHostDevice *box, uint8_t interface_number) {
	for (IOUSBHostInterface *interface in box.interfaces) {
		const IOUSBInterfaceDescriptor *descriptor = interface.interfaceDescriptor;
		if (descriptor != NULL && descriptor->bInterfaceNumber == interface_number) {
			return interface;
		}
	}
	return nil;
}

static void box_close_interfaces(BoxUSBHostDevice *box) {
	for (IOUSBHostPipe *pipe in box.pipes.allValues) {
		[pipe abortWithOption:IOUSBHostAbortOptionSynchronous error:nil];
	}
	[box.pipes removeAllObjects];
	for (IOUSBHostInterface *interface in box.interfaces) {
		[interface destroy];
	}
	[box.interfaces removeAllObjects];
}

static uint8_t box_request_direction(IOUSBDeviceRequest request) {
	return request.bmRequestType & kIOUSBDeviceRequestDirectionMask;
}

static uint8_t box_request_type(IOUSBDeviceRequest request) {
	return request.bmRequestType & kIOUSBDeviceRequestTypeMask;
}

static uint8_t box_request_recipient(IOUSBDeviceRequest request) {
	return request.bmRequestType & kIOUSBDeviceRequestRecipientMask;
}

static BOOL box_request_is_set_configuration(IOUSBDeviceRequest request) {
	return box_request_direction(request) == kIOUSBDeviceRequestDirectionOut &&
		box_request_type(request) == kIOUSBDeviceRequestTypeStandard &&
		box_request_recipient(request) == kIOUSBDeviceRequestRecipientDevice &&
		request.bRequest == kIOUSBDeviceRequestSetConfiguration &&
		request.wIndex == 0 &&
		request.wLength == 0;
}

static BOOL box_request_is_set_interface(IOUSBDeviceRequest request) {
	return box_request_direction(request) == kIOUSBDeviceRequestDirectionOut &&
		box_request_type(request) == kIOUSBDeviceRequestTypeStandard &&
		box_request_recipient(request) == kIOUSBDeviceRequestRecipientInterface &&
		request.bRequest == kIOUSBDeviceRequestSetInterface &&
		request.wLength == 0;
}

static BOOL box_request_is_clear_endpoint_halt(IOUSBDeviceRequest request) {
	return box_request_direction(request) == kIOUSBDeviceRequestDirectionOut &&
		box_request_type(request) == kIOUSBDeviceRequestTypeStandard &&
		box_request_recipient(request) == kIOUSBDeviceRequestRecipientEndpoint &&
		request.bRequest == kIOUSBDeviceRequestClearFeature &&
		request.wValue == IOUSBEndpointFeatureSelectorStall &&
		request.wLength == 0;
}

static BOOL box_handle_set_configuration(BoxUSBHostDevice *box, IOUSBDeviceRequest request, NSError **error) {
#if TARGET_OS_OSX
	BOOL matchInterfaces = YES;
#else
	BOOL matchInterfaces = NO;
#endif
	__block BOOL ok = NO;
	__block NSError *configureError = nil;
	[box withStateLock:^{
		box_close_interfaces(box);
		NSError *blockError = nil;
		ok = [box.device configureWithValue:request.wValue matchInterfaces:matchInterfaces error:&blockError];
		configureError = blockError;
		box_load_interfaces(box);
	}];
	*error = configureError;
	return ok;
}

static BOOL box_handle_set_interface(BoxUSBHostDevice *box, IOUSBDeviceRequest request, NSError **error) {
	__block BOOL ok = NO;
	__block NSError *selectError = nil;
	[box withStateLock:^{
		IOUSBHostInterface *interface = box_interface_for_number(box, request.wIndex & 0xff);
		if (interface == nil) {
			selectError = [NSError errorWithDomain:NSMachErrorDomain code:kIOReturnNotFound userInfo:nil];
			return;
		}
		// This aborts the transfers of the interface and invalidates its pipes.
		NSError *blockError = nil;
		ok = [interface selectAlternateSetting:request.wValue error:&blockError];
		selectError = blockError;
		for (NSNumber *endpoint in box.pipes.allKeys) {
			if (box.pipes[endpoint].hostInterface == interface) {
				[box.pipes removeObjectForKey:endpoint];
			}
		}
	}];
	*error = selectError;
	return ok;
}

static BOOL box_handle_clear_endpoint_halt(BoxUSBHostDevice *box, IOUSBDeviceRequest request, NSError **error) {
	uint8_t endpoint = (uint8_t)(request.wIndex & 0xff);
	if ((endpoint & kIOUSBEndpointDescriptorNumber) == 0) {
		return [box.device sendDeviceRequest:request data:nil bytesTransferred:NULL completionTimeout:box_usbhost_control_timeout() error:error];
	}
	IOUSBHostPipe *pipe = box_pipe_for_endpoint(box, endpoint);
	if (pipe == nil) {
		*error = [NSError errorWithDomain:NSMachErrorDomain code:kIOReturnNotFound userInfo:nil];
		return NO;
	}
	return [pipe clearStallWithError:error];
}

static BOOL box_dispatch_control_request(BoxUSBHostDevice *box, IOUSBDeviceRequest request, NSMutableData *payload, NSUInteger *actual, NSError **error) {
	if (box_request_is_set_configuration(request)) {
		return box_handle_set_configuration(box, request, error);
	}
	if (box_request_is_set_interface(request)) {
		return box_handle_set_interface(box, request, error);
	}
	if (box_request_is_clear_endpoint_halt(request)) {
		return box_handle_clear_endpoint_halt(box, request, error);
	}
	return [box.device sendDeviceRequest:request data:payload bytesTransferred:actual completionTimeout:box_usbhost_control_timeout() error:error];
}

bool box_usbhost_copy_devices(box_usbhost_device_list_t *out, char **error_out) {
	if (out == NULL) {
		box_set_error_string(error_out, @"IOUSBHost copy devices: missing output");
		return false;
	}
	memset(out, 0, sizeof(*out));
	if (!box_usbhost_load(error_out)) {
		return false;
	}
	@autoreleasepool {
		CFMutableDictionaryRef matching = box_usbhost_device_matching_dictionary();
		io_iterator_t iterator = IO_OBJECT_NULL;
		kern_return_t kr = IOServiceGetMatchingServices(kIOMainPortDefault, matching, &iterator);
		if (kr != KERN_SUCCESS) {
			box_set_error_string(error_out, [NSString stringWithFormat:@"IOServiceGetMatchingServices(IOUSBHostDevice): 0x%x", kr]);
			return false;
		}
		NSMutableData *data = [NSMutableData data];
		io_service_t service = IO_OBJECT_NULL;
		while ((service = IOIteratorNext(iterator)) != IO_OBJECT_NULL) {
			box_usbhost_device_info_t info;
			box_fill_registry_info(service, &info);
			[data appendBytes:&info length:sizeof(info)];
			IOObjectRelease(service);
		}
		IOObjectRelease(iterator);
		out->count = data.length / sizeof(box_usbhost_device_info_t);
		if (out->count > 0) {
			out->items = malloc(data.length);
			if (out->items == NULL) {
				box_set_error_string(error_out, @"IOUSBHost copy devices: allocate list");
				out->count = 0;
				return false;
			}
			memcpy(out->items, data.bytes, data.length);
		}
		return true;
	}
}

void box_usbhost_device_list_free(box_usbhost_device_list_t *list) {
	if (list == NULL) {
		return;
	}
	free(list->items);
	list->items = NULL;
	list->count = 0;
}

box_usbhost_device_watcher_t *box_usbhost_device_watcher_create(uintptr_t ref, char **error_out) {
	if (!box_usbhost_load(error_out)) {
		return NULL;
	}
	@autoreleasepool {
		box_usbhost_device_watcher_t *watcher = calloc(1, sizeof(*watcher));
		if (watcher == NULL) {
			box_set_error_string(error_out, @"IOUSBHost watcher: allocate watcher");
			return NULL;
		}
		watcher->ref = ref;
		watcher->port = IONotificationPortCreate(kIOMainPortDefault);
		if (watcher->port == NULL) {
			box_set_error_string(error_out, @"IONotificationPortCreate(IOUSBHostDevice)");
			box_usbhost_device_watcher_destroy(watcher);
			return NULL;
		}
		dispatch_queue_t queue = dispatch_queue_create("io.nekohasekai.sing-usbip.usbhost-watch", DISPATCH_QUEUE_SERIAL);
		watcher->queue = (void *)CFBridgingRetain(queue);
		IONotificationPortSetDispatchQueue(watcher->port, queue);

		CFMutableDictionaryRef matching = box_usbhost_device_matching_dictionary();
		kern_return_t kr = IOServiceAddMatchingNotification(watcher->port,
		                                                    kIOFirstMatchNotification,
		                                                    matching,
		                                                    box_usbhost_device_watcher_callback,
		                                                    (void *)ref,
		                                                    &watcher->matched);
		if (kr != KERN_SUCCESS) {
			box_set_error_string(error_out, [NSString stringWithFormat:@"IOServiceAddMatchingNotification(first match IOUSBHostDevice): 0x%x", kr]);
			box_usbhost_device_watcher_destroy(watcher);
			return NULL;
		}
		box_usbhost_device_watcher_drain(watcher->matched);

		matching = box_usbhost_device_matching_dictionary();
		kr = IOServiceAddMatchingNotification(watcher->port,
		                                      kIOTerminatedNotification,
		                                      matching,
		                                      box_usbhost_device_watcher_callback,
		                                      (void *)ref,
		                                      &watcher->terminated);
		if (kr != KERN_SUCCESS) {
			box_set_error_string(error_out, [NSString stringWithFormat:@"IOServiceAddMatchingNotification(terminated IOUSBHostDevice): 0x%x", kr]);
			box_usbhost_device_watcher_destroy(watcher);
			return NULL;
		}
		box_usbhost_device_watcher_drain(watcher->terminated);
		return watcher;
	}
}

// Teardown order matters: destroying the notification port stops new
// callback dispatches, the queue drain completes any callback already
// enqueued, and only then is it safe to release the iterators those
// callbacks call IOIteratorNext on. Releasing the iterators first lets
// a queued callback run against a released handle.
void box_usbhost_device_watcher_destroy(box_usbhost_device_watcher_t *watcher) {
	if (watcher == NULL) {
		return;
	}
	if (watcher->port != NULL) {
		IONotificationPortDestroy(watcher->port);
		watcher->port = NULL;
	}
	box_usbhost_drain_and_release_queue(&watcher->queue);
	if (watcher->matched != IO_OBJECT_NULL) {
		IOObjectRelease(watcher->matched);
		watcher->matched = IO_OBJECT_NULL;
	}
	if (watcher->terminated != IO_OBJECT_NULL) {
		IOObjectRelease(watcher->terminated);
		watcher->terminated = IO_OBJECT_NULL;
	}
	free(watcher);
}

box_usbhost_device_t *box_usbhost_device_open(uint64_t registry_id, bool capture, box_usbhost_device_info_t *info_out, int32_t *status_out, char **error_out) {
	@autoreleasepool {
		if (status_out != NULL) {
			*status_out = 0;
		}
		if (!box_usbhost_load(error_out)) {
			return NULL;
		}
		CFMutableDictionaryRef matching = IORegistryEntryIDMatching(registry_id);
		io_service_t service = IOServiceGetMatchingService(kIOMainPortDefault, matching);
		if (service == IO_OBJECT_NULL) {
			box_set_error_string(error_out, [NSString stringWithFormat:@"IORegistryEntryIDMatching(%llu): no IOUSBHostDevice", registry_id]);
			return NULL;
		}
		box_usbhost_device_info_t info;
		box_fill_registry_info(service, &info);
		NSError *error = nil;
#if TARGET_OS_OSX
		IOUSBHostObjectInitOptions options = capture ? IOUSBHostObjectInitOptionsDeviceCapture : IOUSBHostObjectInitOptionsNone;
#else
		IOUSBHostObjectInitOptions options = IOUSBHostObjectInitOptionsNone;
		if (capture) {
			kern_return_t kr = box_usbhost_reenumerate(service, box_usbhost_reenumerate_capture);
			if (kr != KERN_SUCCESS) {
				IOObjectRelease(service);
				if (status_out != NULL) {
					*status_out = kr;
				}
				box_set_error_string(error_out, [NSString stringWithFormat:@"capture IOUSBHostDevice: 0x%x", kr]);
				return NULL;
			}
		}
#endif
		IOUSBHostDevice *host_device = [[BOX_USBHOST_CLASS(IOUSBHostDevice) alloc] initWithIOService:service
		                                                                                     options:options
		                                                                                       queue:nil
		                                                                                       error:&error
		                                                                             interestHandler:nil];
		if (host_device == nil) {
#if !TARGET_OS_OSX
			if (capture) {
				box_usbhost_reenumerate(service, box_usbhost_reenumerate_release);
			}
#endif
			IOObjectRelease(service);
			if (status_out != NULL) {
				*status_out = (int32_t)(error != nil ? error.code : kIOReturnError);
			}
			box_set_error_from_nserror(error_out, @"IOUSBHostDevice initWithIOService", error);
			return NULL;
		}
		BoxUSBHostDevice *box = [[BoxUSBHostDevice alloc] init];
		box.device = host_device;
#if TARGET_OS_OSX
		IOObjectRelease(service);
#else
		if (capture) {
			box.capturedService = service;
		} else {
			IOObjectRelease(service);
		}
#endif
		box.pipes = [NSMutableDictionary dictionary];
		box.interfaces = [NSMutableArray array];
		box_load_interfaces(box);
		box_fill_info_from_device(box, &info);
		if (info_out != NULL) {
			*info_out = info;
		}
		box_usbhost_device_t *handle = calloc(1, sizeof(*handle));
		handle->object = (void *)CFBridgingRetain(box);
		return handle;
	}
}

void box_usbhost_device_close(box_usbhost_device_t *device) {
	BoxUSBHostDevice *box = box_device(device);
	if (box != nil) {
		[box.device destroy];
#if !TARGET_OS_OSX
		if (box.capturedService != IO_OBJECT_NULL) {
			box_usbhost_reenumerate(box.capturedService, box_usbhost_reenumerate_release);
			IOObjectRelease(box.capturedService);
		}
#endif
		CFBridgingRelease(device->object);
	}
	free(device);
}

// The kernel aborts a synchronous request when its thread receives a signal,
// and the Go runtime signals threads to preempt goroutines.
static sigset_t box_usbhost_block_signals(void) {
	sigset_t blocked;
	sigset_t previous;
	sigfillset(&blocked);
	pthread_sigmask(SIG_SETMASK, &blocked, &previous);
	return previous;
}

static void box_usbhost_restore_signals(sigset_t previous) {
	pthread_sigmask(SIG_SETMASK, &previous, NULL);
}

bool box_usbhost_device_control(box_usbhost_device_t *device, const uint8_t setup[8], uint8_t *data, size_t data_len, size_t *actual_out, int32_t *status_out, char **error_out) {
	BoxUSBHostDevice *box = box_device(device);
	if (box == nil || setup == NULL) {
		box_set_error_string(error_out, @"IOUSBHostDevice control: invalid handle");
		return false;
	}
	@autoreleasepool {
		IOUSBDeviceRequest request;
		request.bmRequestType = setup[0];
		request.bRequest = setup[1];
		request.wValue = setup[2] | ((uint16_t)setup[3] << 8);
		request.wIndex = setup[4] | ((uint16_t)setup[5] << 8);
		request.wLength = setup[6] | ((uint16_t)setup[7] << 8);
		NSMutableData *payload = nil;
		if (data_len > 0) {
			payload = [NSMutableData dataWithLength:data_len];
			if ((request.bmRequestType & kIOUSBDeviceRequestDirectionMask) == kIOUSBDeviceRequestDirectionOut && data != NULL) {
				memcpy(payload.mutableBytes, data, data_len);
			}
		}
		NSError *error = nil;
		NSUInteger actual = 0;
		sigset_t signals = box_usbhost_block_signals();
		BOOL ok = box_dispatch_control_request(box, request, payload, &actual, &error);
		box_usbhost_restore_signals(signals);
		if (actual_out != NULL) {
			*actual_out = actual;
		}
		if (status_out != NULL) {
			*status_out = ok ? 0 : (int32_t)(error != nil ? error.code : kIOReturnError);
		}
		if (ok && data_len > 0 && data != NULL && (request.bmRequestType & kIOUSBDeviceRequestDirectionMask) == kIOUSBDeviceRequestDirectionIn) {
			memcpy(data, payload.bytes, actual <= data_len ? actual : data_len);
		}
		return true;
	}
}

bool box_usbhost_device_io(box_usbhost_device_t *device, uint8_t endpoint, uint8_t *data, size_t data_len, bool zero_packet, size_t *actual_out, int32_t *status_out, char **error_out) {
	BoxUSBHostDevice *box = box_device(device);
	if (box == nil) {
		box_set_error_string(error_out, @"IOUSBHostPipe IO: invalid handle");
		return false;
	}
	IOUSBHostPipe *pipe = box_pipe_for_endpoint(box, endpoint);
	if (pipe == nil) {
		box_set_error_string(error_out, [NSString stringWithFormat:@"IOUSBHostInterface copyPipeWithAddress(0x%02x)", endpoint]);
		return false;
	}
	@autoreleasepool {
		NSMutableData *payload = data_len > 0 ? [NSMutableData dataWithLength:data_len] : nil;
		if ((endpoint & kIOUSBEndpointDescriptorDirection) == kIOUSBEndpointDescriptorDirectionOut && data_len > 0 && data != NULL) {
			memcpy(payload.mutableBytes, data, data_len);
		}
		NSError *error = nil;
		NSUInteger actual = 0;
		sigset_t signals = box_usbhost_block_signals();
		BOOL ok = [pipe sendIORequestWithData:payload bytesTransferred:&actual completionTimeout:0 error:&error];
		if (ok && zero_packet && (endpoint & 0x80) == 0 && actual == data_len && data_len > 0) {
			const __auto_type descriptors = pipe.descriptors;
			if (descriptors != NULL && (descriptors->descriptor.bmAttributes & 3) == 2) {
				uint16_t packet_size = USBToHost16(descriptors->descriptor.wMaxPacketSize) & 0x7ff;
				if (packet_size > 0 && actual % packet_size == 0) {
					NSUInteger zero = 0;
					ok = [pipe sendIORequestWithData:nil bytesTransferred:&zero completionTimeout:0 error:&error];
				}
			}
		}
		box_usbhost_restore_signals(signals);
		if (actual_out != NULL) {
			*actual_out = actual;
		}
		if (status_out != NULL) {
			*status_out = ok ? 0 : (int32_t)(error != nil ? error.code : kIOReturnError);
		}
		if (ok && (endpoint & kIOUSBEndpointDescriptorDirection) == kIOUSBEndpointDescriptorDirectionIn && data_len > 0 && data != NULL) {
			memcpy(data, payload.bytes, actual <= data_len ? actual : data_len);
		}
		return true;
	}
}

bool box_usbhost_device_iso(box_usbhost_device_t *device, uint8_t endpoint, uint8_t *data, size_t data_len, int32_t start_frame, bool asap, box_usbhost_iso_packet_t *packets, size_t packet_count, size_t *actual_out, int32_t *status_out, char **error_out) {
	BoxUSBHostDevice *box = box_device(device);
	if (box == nil) {
		box_set_error_string(error_out, @"IOUSBHostPipe isochronous IO: invalid handle");
		return false;
	}
	IOUSBHostPipe *pipe = box_pipe_for_endpoint(box, endpoint);
	if (pipe == nil) {
		box_set_error_string(error_out, [NSString stringWithFormat:@"IOUSBHostInterface copyPipeWithAddress(0x%02x)", endpoint]);
		return false;
	}
	@autoreleasepool {
		NSMutableData *payload = data_len > 0 ? [NSMutableData dataWithLength:data_len] : nil;
		if ((endpoint & kIOUSBEndpointDescriptorDirection) == kIOUSBEndpointDescriptorDirectionOut && data_len > 0 && data != NULL) {
			memcpy(payload.mutableBytes, data, data_len);
		}
		IOUSBHostIsochronousTransaction *transactions = calloc(packet_count, sizeof(*transactions));
		if (transactions == NULL && packet_count > 0) {
			box_set_error_string(error_out, @"IOUSBHostPipe isochronous IO: allocate transactions");
			return false;
		}
		for (size_t i = 0; i < packet_count; i++) {
			transactions[i].requestCount = packets[i].length > 0 ? (uint32_t)packets[i].length : 0;
			transactions[i].offset = packets[i].offset > 0 ? (uint32_t)packets[i].offset : 0;
		}
		NSError *error = nil;
		// Apple's IOUSBHostPipe iso API uses firstFrameNumber=0 as the ASAP
		// signal. Trust the wire-level ASAP flag end-to-end; round-trip the
		// int32 bit pattern through uint32 so a Go-side wraparound stays
		// non-negative when widened to uint64.
		uint64_t firstFrameNumber = asap ? 0 : (uint64_t)(uint32_t)start_frame;
		sigset_t signals = box_usbhost_block_signals();
		BOOL ok = [pipe sendIORequestWithData:payload
		                      transactionList:transactions
		                 transactionListCount:packet_count
		                     firstFrameNumber:firstFrameNumber
		                              options:IOUSBHostIsochronousTransferOptionsNone
		                                error:&error];
		box_usbhost_restore_signals(signals);
		size_t actual = 0;
		for (size_t i = 0; i < packet_count; i++) {
			packets[i].actual_length = (int32_t)transactions[i].completeCount;
			// Per-frame status must pass through even when the overall
			// request succeeds: an importer's class driver relies on
			// individual frame errors (CRC, underrun) that do not fail
			// the whole URB.
			packets[i].status = (int32_t)transactions[i].status;
			actual += transactions[i].completeCount;
		}
		free(transactions);
		if (actual_out != NULL) {
			*actual_out = actual;
		}
		if (status_out != NULL) {
			*status_out = ok ? 0 : (int32_t)(error != nil ? error.code : kIOReturnError);
		}
		if (ok && (endpoint & kIOUSBEndpointDescriptorDirection) == kIOUSBEndpointDescriptorDirectionIn && data_len > 0 && data != NULL) {
			const uint8_t *src = payload.bytes;
			for (size_t i = 0; i < packet_count; i++) {
				int32_t signed_offset = packets[i].offset;
				int32_t signed_length = packets[i].actual_length;
				if (signed_length <= 0 || signed_offset < 0) {
					continue;
				}
				size_t offset = (size_t)signed_offset;
				size_t length = (size_t)signed_length;
				if (offset >= data_len) {
					continue;
				}
				if (offset + length > data_len) {
					length = data_len - offset;
				}
				memcpy(data + offset, src + offset, length);
			}
		}
		return true;
	}
}

bool box_usbhost_device_abort_endpoint(box_usbhost_device_t *device, uint8_t endpoint, char **error_out) {
	BoxUSBHostDevice *box = box_device(device);
	if (box == nil) {
		box_set_error_string(error_out, @"IOUSBHost abort: invalid device handle");
		return false;
	}
	NSError *error = nil;
	BOOL ok;
	if ((endpoint & kIOUSBEndpointDescriptorNumber) == 0) {
		ok = [box.device abortDeviceRequestsWithOption:IOUSBHostAbortOptionSynchronous error:&error];
	} else {
		IOUSBHostPipe *pipe = box_pipe_for_endpoint(box, endpoint);
		if (pipe == nil) {
			return true;
		}
		ok = [pipe abortWithOption:IOUSBHostAbortOptionSynchronous error:&error];
	}
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHost abort", error);
	}
	return ok;
}
