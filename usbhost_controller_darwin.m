//go:build cgo && !ios

#import "usbhost_controller_darwin.h"
#import "usbhost_darwin_internal.h"

#import <IOUSBHost/AppleUSBDescriptorParsing.h>
#import <mach/mach_time.h>
#import <IOKit/usb/IOUSBHostFamilyDefinitions.h>
#import <objc/runtime.h>

@interface BoxUSBHostController : NSObject
@property(nonatomic, strong) IOUSBHostControllerInterface *controller;
@property(nonatomic, assign) uintptr_t ref;
@end

@implementation BoxUSBHostController
@end

struct box_usbhost_controller {
	void *object;
	void *queue;
};

struct box_usbhost_device_sm {
	void *object;
};

struct box_usbhost_endpoint_sm {
	void *object;
};

static BoxUSBHostController *box_controller(box_usbhost_controller_t *controller) {
	return controller == NULL ? nil : (__bridge BoxUSBHostController *)controller->object;
}

static IOUSBHostCIDeviceStateMachine *box_device_sm(box_usbhost_device_sm_t *device) {
	return device == NULL ? nil : (__bridge IOUSBHostCIDeviceStateMachine *)device->object;
}

static IOUSBHostCIEndpointStateMachine *box_endpoint_sm(box_usbhost_endpoint_sm_t *endpoint) {
	return endpoint == NULL ? nil : (__bridge IOUSBHostCIEndpointStateMachine *)endpoint->object;
}

static IOUSBHostCIDeviceSpeed box_ci_speed(uint32_t usbip_speed) {
	switch (usbip_speed) {
	case 1:
		return IOUSBHostCIDeviceSpeedLow;
	case 2:
		return IOUSBHostCIDeviceSpeedFull;
	case 3:
		return IOUSBHostCIDeviceSpeedHigh;
	case 5:
		return IOUSBHostCIDeviceSpeedSuper;
	case 6:
		return IOUSBHostCIDeviceSpeedSuperPlus;
	default:
		return IOUSBHostCIDeviceSpeedFull;
	}
}

static char box_interest_key;

// Interest notifications arrive on a separate queue. Forward exceptions to
// the same queue drained before the Go callback handle is released.
static void box_controller_interest(void *refCon, io_service_t service, uint32_t type, void *argument) {
	if (type != kUSBHostMessageControllerException) {
		return;
	}
	id controller = (__bridge id)refCon;
	@synchronized (controller) {
		void (^handler)(uintptr_t) = objc_getAssociatedObject(controller, &box_interest_key);
		if (handler != nil) {
			handler((uintptr_t)argument);
		}
	}
}

box_usbhost_controller_t *box_usbhost_controller_create(uintptr_t ref, uint8_t port_count, uint32_t speed, char **error_out) {
	@autoreleasepool {
		if (port_count == 0 || port_count > 15) {
			box_set_error_string(error_out, @"IOUSBHostControllerInterface: invalid port count");
			return NULL;
		}
		NSMutableData *capabilities = [NSMutableData data];
		IOUSBHostCIMessage controller_capabilities = {
			.control = (IOUSBHostCIMessageTypeControllerCapabilities << IOUSBHostCIMessageControlTypePhase)
				| IOUSBHostCIMessageControlNoResponse
				| IOUSBHostCIMessageControlValid
				| (port_count << IOUSBHostCICapabilitiesMessageControlPortCountPhase),
			.data0 = (1 << IOUSBHostCICapabilitiesMessageData0CommandTimeoutThresholdPhase)
				| (2 << IOUSBHostCICapabilitiesMessageData0ConnectionLatencyPhase),
			.data1 = 0,
		};
		[capabilities appendBytes:&controller_capabilities length:sizeof(controller_capabilities)];
		for (uint8_t port = 1; port <= port_count; port++) {
			IOUSBHostCIMessage port_capabilities = {
				.control = (IOUSBHostCIMessageTypePortCapabilities << IOUSBHostCIMessageControlTypePhase)
					| IOUSBHostCIMessageControlNoResponse
					| IOUSBHostCIMessageControlValid
					| (port << IOUSBHostCIPortCapabilitiesMessageControlPortNumberPhase),
				.data0 = (125 << IOUSBHostCIPortCapabilitiesMessageData0MaxPowerPhase),
				.data1 = 0,
			};
			[capabilities appendBytes:&port_capabilities length:sizeof(port_capabilities)];
		}
		IOUSBHostControllerInterfaceCommandHandler command_handler = ^(IOUSBHostControllerInterface *controller, IOUSBHostCIMessage command) {
			box_usbip_darwin_controller_command(ref, command);
		};
		IOUSBHostControllerInterfaceDoorbellHandler doorbell_handler = ^(IOUSBHostControllerInterface *controller, IOUSBHostCIDoorbell *doorbells, uint32_t count) {
			for (uint32_t i = 0; i < count; i++) {
				box_usbip_darwin_controller_doorbell(ref, doorbells[i]);
			}
		};
		dispatch_queue_t queue = dispatch_queue_create("io.nekohasekai.sing-usbip.usbhost-controller", DISPATCH_QUEUE_SERIAL);
		NSError *error = nil;
		IOUSBHostControllerInterface *controller = [[IOUSBHostControllerInterface alloc] initWithCapabilities:capabilities
		                                                                                                queue:queue
		                                                                                      interruptRateHz:0
		                                                                                                error:&error
		                                                                                       commandHandler:command_handler
		                                                                                      doorbellHandler:doorbell_handler
		                                                                                      interestHandler:box_controller_interest];
		if (controller == nil || error.code != KERN_SUCCESS) {
			box_set_error_from_nserror(error_out, @"IOUSBHostControllerInterface initWithCapabilities", error);
			return NULL;
		}
		BoxUSBHostController *box = [[BoxUSBHostController alloc] init];
		objc_setAssociatedObject(controller, &box_interest_key, ^(uintptr_t code) {
			dispatch_async(queue, ^{
				box_usbip_darwin_controller_exception(ref, code);
			});
		}, OBJC_ASSOCIATION_COPY);
		box.controller = controller;
		box.ref = ref;
		box_usbhost_controller_t *handle = calloc(1, sizeof(*handle));
		handle->object = (void *)CFBridgingRetain(box);
		handle->queue = (void *)CFBridgingRetain(queue);
		return handle;
	}
}

void box_usbhost_controller_destroy(box_usbhost_controller_t *controller) {
	if (controller == NULL) {
		return;
	}
	BoxUSBHostController *box = box_controller(controller);
	if (box != nil) {
		@synchronized (box.controller) {
			objc_setAssociatedObject(box.controller, &box_interest_key, nil, OBJC_ASSOCIATION_ASSIGN);
		}
		[box.controller destroy];
	}
	// Drain the serial command/doorbell queue before releasing the
	// BoxUSBHostController wrapper (and, on the Go side, before deleting the
	// cgo.Handle paired with the callback ref). This mirrors the watcher's
	// teardown.
	box_usbhost_drain_and_release_queue(&controller->queue);
	if (controller->object != NULL) {
		CFBridgingRelease(controller->object);
		controller->object = NULL;
	}
	free(controller);
}

bool box_usbhost_controller_respond(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, int status, char **error_out) {
	BoxUSBHostController *box = box_controller(controller);
	if (box == nil || command == NULL) {
		box_set_error_string(error_out, @"IOUSBHostCIControllerStateMachine respond: invalid handle");
		return false;
	}
	NSError *error = nil;
	IOUSBHostCIControllerStateMachine *state_machine = box.controller.controllerStateMachine;
	if (![state_machine inspectCommand:command error:&error]) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIControllerStateMachine inspectCommand", error);
		return false;
	}
	BOOL ok = [state_machine respondToCommand:command status:(IOUSBHostCIMessageStatus)status error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIControllerStateMachine respondToCommand", error);
	}
	return ok;
}

bool box_usbhost_controller_respond_frame(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, int status, uint64_t frame, uint64_t timestamp, char **error_out) {
	BoxUSBHostController *box = box_controller(controller);
	NSError *error = nil;
	IOUSBHostCIControllerStateMachine *state_machine = box.controller.controllerStateMachine;
	if (![state_machine inspectCommand:command error:&error]) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIControllerStateMachine inspectCommand", error);
		return false;
	}
	BOOL ok = [state_machine respondToCommand:command status:(IOUSBHostCIMessageStatus)status frame:frame timestamp:timestamp error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIControllerStateMachine respondToCommand(frame)", error);
	}
	return ok;
}

bool box_usbhost_port_respond(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, int status, bool powered, bool connected, uint32_t speed, char **error_out) {
	BoxUSBHostController *box = box_controller(controller);
	if (box == nil || command == NULL) {
		box_set_error_string(error_out, @"IOUSBHostCIPortStateMachine respond: invalid handle");
		return false;
	}
	NSError *error = nil;
	IOUSBHostCIPortStateMachine *port = [box.controller getPortStateMachineForCommand:command error:&error];
	if (port == nil || ![port inspectCommand:command error:&error]) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIPortStateMachine inspectCommand", error);
		return false;
	}
	port.powered = powered;
	if (powered) {
		port.connected = connected;
		[port updateLinkState:connected ? IOUSBHostCILinkStateU0 : IOUSBHostCILinkStateRxDetect speed:box_ci_speed(speed) inhibitLinkStateChange:NO error:&error];
	}
	BOOL ok = [port respondToCommand:command status:(IOUSBHostCIMessageStatus)status error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIPortStateMachine respondToCommand", error);
	}
	return ok;
}

box_usbhost_device_sm_t *box_usbhost_device_sm_create(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, char **error_out) {
	BoxUSBHostController *box = box_controller(controller);
	NSError *error = nil;
	IOUSBHostCIDeviceStateMachine *device = [[IOUSBHostCIDeviceStateMachine alloc] initWithInterface:box.controller command:command error:&error];
	if (device == nil) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIDeviceStateMachine initWithInterface", error);
		return NULL;
	}
	box_usbhost_device_sm_t *handle = calloc(1, sizeof(*handle));
	handle->object = (void *)CFBridgingRetain(device);
	return handle;
}

void box_usbhost_device_sm_destroy(box_usbhost_device_sm_t *device) {
	if (device != NULL && device->object != NULL) {
		CFBridgingRelease(device->object);
	}
	free(device);
}

bool box_usbhost_device_sm_respond(box_usbhost_device_sm_t *device, const IOUSBHostCIMessage *command, int status, char **error_out) {
	IOUSBHostCIDeviceStateMachine *state_machine = box_device_sm(device);
	NSError *error = nil;
	if (![state_machine inspectCommand:command error:&error]) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIDeviceStateMachine inspectCommand", error);
		return false;
	}
	BOOL ok = [state_machine respondToCommand:command status:(IOUSBHostCIMessageStatus)status error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIDeviceStateMachine respondToCommand", error);
	}
	return ok;
}

bool box_usbhost_device_sm_respond_create(box_usbhost_device_sm_t *device, const IOUSBHostCIMessage *command, int status, uint8_t device_address, char **error_out) {
	IOUSBHostCIDeviceStateMachine *state_machine = box_device_sm(device);
	NSError *error = nil;
	BOOL ok = [state_machine respondToCommand:command status:(IOUSBHostCIMessageStatus)status deviceAddress:device_address error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIDeviceStateMachine respondToCommand(create)", error);
	}
	return ok;
}

box_usbhost_endpoint_sm_t *box_usbhost_endpoint_sm_create(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, char **error_out) {
	BoxUSBHostController *box = box_controller(controller);
	NSError *error = nil;
	IOUSBHostCIEndpointStateMachine *endpoint = [[IOUSBHostCIEndpointStateMachine alloc] initWithInterface:box.controller command:command error:&error];
	if (endpoint == nil) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIEndpointStateMachine initWithInterface", error);
		return NULL;
	}
	box_usbhost_endpoint_sm_t *handle = calloc(1, sizeof(*handle));
	handle->object = (void *)CFBridgingRetain(endpoint);
	return handle;
}

void box_usbhost_endpoint_sm_destroy(box_usbhost_endpoint_sm_t *endpoint) {
	if (endpoint != NULL && endpoint->object != NULL) {
		CFBridgingRelease(endpoint->object);
	}
	free(endpoint);
}

bool box_usbhost_endpoint_sm_inspect(box_usbhost_endpoint_sm_t *endpoint, const IOUSBHostCIMessage *command, char **error_out) {
	IOUSBHostCIEndpointStateMachine *state_machine = box_endpoint_sm(endpoint);
	NSError *error = nil;
	if (![state_machine inspectCommand:command error:&error]) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIEndpointStateMachine inspectCommand", error);
		return false;
	}
	return true;
}

bool box_usbhost_endpoint_sm_halted(box_usbhost_endpoint_sm_t *endpoint) {
	return box_endpoint_sm(endpoint).endpointState == IOUSBHostCIEndpointStateHalted;
}

bool box_usbhost_endpoint_sm_respond(box_usbhost_endpoint_sm_t *endpoint, const IOUSBHostCIMessage *command, int status, char **error_out) {
	IOUSBHostCIEndpointStateMachine *state_machine = box_endpoint_sm(endpoint);
	NSError *error = nil;
	BOOL ok = [state_machine respondToCommand:command status:(IOUSBHostCIMessageStatus)status error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIEndpointStateMachine respondToCommand", error);
	}
	return ok;
}

bool box_usbhost_endpoint_sm_process_doorbell(box_usbhost_endpoint_sm_t *endpoint, uint32_t doorbell, char **error_out) {
	IOUSBHostCIEndpointStateMachine *state_machine = box_endpoint_sm(endpoint);
	NSError *error = nil;
	BOOL ok = [state_machine processDoorbell:(IOUSBHostCIDoorbell)doorbell error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIEndpointStateMachine processDoorbell", error);
	}
	return ok;
}

const IOUSBHostCIMessage *box_usbhost_endpoint_sm_current_transfer(box_usbhost_endpoint_sm_t *endpoint) {
	IOUSBHostCIEndpointStateMachine *state_machine = box_endpoint_sm(endpoint);
	return state_machine.endpointState == IOUSBHostCIEndpointStateActive ? state_machine.currentTransferMessage : NULL;
}

bool box_usbhost_endpoint_sm_complete(box_usbhost_endpoint_sm_t *endpoint, const IOUSBHostCIMessage *message, int status, size_t transfer_length, char **error_out) {
	IOUSBHostCIEndpointStateMachine *state_machine = box_endpoint_sm(endpoint);
	NSError *error = nil;
	BOOL ok = [state_machine enqueueTransferCompletionForMessage:message status:(IOUSBHostCIMessageStatus)status transferLength:transfer_length error:&error];
	if (!ok) {
		box_set_error_from_nserror(error_out, @"IOUSBHostCIEndpointStateMachine enqueueTransferCompletion", error);
	}
	return ok;
}

uint8_t box_usbhost_ci_message_type(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint8_t)IOUSBHostCIMessageTypeFromMessage(message);
}

uint8_t box_usbhost_ci_message_status(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint8_t)IOUSBHostCIMessageStatusFromMessage(message);
}

bool box_usbhost_ci_message_valid(const IOUSBHostCIMessage *message) {
	return message != NULL && (message->control & IOUSBHostCIMessageControlValid) != 0;
}

bool box_usbhost_ci_message_no_response(const IOUSBHostCIMessage *message) {
	return message != NULL && (message->control & IOUSBHostCIMessageControlNoResponse) != 0;
}

uint8_t box_usbhost_ci_message_device_address(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint8_t)((message->data0 & IOUSBHostCICommandMessageData0DeviceAddress) >> IOUSBHostCICommandMessageData0DeviceAddressPhase);
}

uint8_t box_usbhost_ci_message_endpoint_address(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint8_t)((message->data0 & IOUSBHostCICommandMessageData0EndpointAddress) >> IOUSBHostCICommandMessageData0EndpointAddressPhase);
}

uint8_t box_usbhost_ci_command_root_port(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint8_t)((message->data0 & IOUSBHostCICommandMessageData0RootPort) >> IOUSBHostCICommandMessageData0RootPortPhase);
}

uint64_t box_usbhost_ci_setup_data(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : message->data1;
}

uint32_t box_usbhost_ci_normal_length(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint32_t)((message->data0 & IOUSBHostCINormalTransferData0Length) >> IOUSBHostCINormalTransferData0LengthPhase);
}

void *box_usbhost_ci_normal_buffer(const IOUSBHostCIMessage *message) {
	return message == NULL ? NULL : (void *)(uintptr_t)message->data1;
}

uint32_t box_usbhost_ci_iso_length(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint32_t)((message->data0 & IOUSBHostCIIsochronousTransferData0Length) >> IOUSBHostCIIsochronousTransferData0LengthPhase);
}

void *box_usbhost_ci_iso_buffer(const IOUSBHostCIMessage *message) {
	return message == NULL ? NULL : (void *)(uintptr_t)message->data1;
}

uint8_t box_usbhost_ci_iso_asap(const IOUSBHostCIMessage *message) {
	return message != NULL && (message->control & IOUSBHostCIIsochronousTransferControlASAP) != 0;
}

uint8_t box_usbhost_ci_iso_frame(const IOUSBHostCIMessage *message) {
	return message == NULL ? 0 : (uint8_t)((message->control & IOUSBHostCIIsochronousTransferControlFrameNumber) >> IOUSBHostCIIsochronousTransferControlFrameNumberPhase);
}

bool box_usbhost_ci_endpoint_descriptor(const IOUSBHostCIMessage *message, uint8_t *transfer_type_out, uint8_t *interval_out) {
	if (message == NULL) {
		return false;
	}
	IOUSBHostCIMessageType type = IOUSBHostCIMessageTypeFromMessage(message);
	if (type != IOUSBHostCIMessageTypeEndpointCreate && type != IOUSBHostCIMessageTypeEndpointUpdate) {
		return false;
	}
	const IOUSBDescriptorHeader *header = (const IOUSBDescriptorHeader *)(uintptr_t)message->data1;
	if (header == NULL) {
		return false;
	}
	const IOUSBEndpointDescriptor *endpoint = NULL;
	if (header->bDescriptorType == kIOUSBDescriptorTypeEndpoint) {
		if (header->bLength >= sizeof(IOUSBEndpointDescriptor)) {
			endpoint = (const IOUSBEndpointDescriptor *)header;
		}
	} else if (header->bDescriptorType == kIOUSBDescriptorTypeConfiguration && header->bLength >= sizeof(IOUSBConfigurationDescriptor)) {
		const IOUSBDescriptorHeader *found = IOUSBGetNextDescriptorWithType(
			(const IOUSBConfigurationDescriptor *)header,
			NULL,
			kIOUSBDescriptorTypeEndpoint);
		if (found != NULL && found->bLength >= sizeof(IOUSBEndpointDescriptor)) {
			endpoint = (const IOUSBEndpointDescriptor *)found;
		}
	}
	if (endpoint == NULL) {
		return false;
	}
	if (transfer_type_out != NULL) {
		*transfer_type_out = IOUSBGetEndpointType(endpoint);
	}
	if (interval_out != NULL) {
		*interval_out = endpoint->bInterval;
	}
	return true;
}

uint64_t box_usbhost_now(void) {
	return mach_absolute_time();
}
