#pragma once

#include <TargetConditionals.h>

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include <IOKit/IOReturn.h>

#if TARGET_OS_OSX
#include <IOKit/usb/IOUSBHostFamilyDefinitions.h>
#include <IOKit/usb/USB.h>
#else
#define kIOUSBPipeStalled ((IOReturn)0xe000404f)
#define kUSBHostReturnPipeStalled ((IOReturn)0xe0005000)
#endif

#define BOX_USBHOST_MAX_INTERFACES 255

typedef struct box_usbhost_interface_info {
	uint8_t class_id;
	uint8_t subclass_id;
	uint8_t protocol_id;
	uint8_t padding;
} box_usbhost_interface_info_t;

typedef struct box_usbhost_device_info {
	uint64_t registry_id;
	uint32_t location_id;
	uint32_t busnum;
	uint32_t devnum;
	uint32_t speed;
	uint16_t vendor_id;
	uint16_t product_id;
	uint16_t bcd_device;
	uint8_t class_id;
	uint8_t subclass_id;
	uint8_t protocol_id;
	uint8_t configuration_value;
	uint8_t num_configurations;
	uint8_t interface_count;
	char busid[32];
	char path[256];
	char serial[128];
	char product[128];
	box_usbhost_interface_info_t interfaces[BOX_USBHOST_MAX_INTERFACES];
} box_usbhost_device_info_t;

typedef struct box_usbhost_device_list {
	size_t count;
	box_usbhost_device_info_t *items;
} box_usbhost_device_list_t;

typedef struct box_usbhost_iso_packet {
	int32_t offset;
	int32_t length;
	int32_t actual_length;
	int32_t status;
} box_usbhost_iso_packet_t;

typedef struct box_usbhost_device box_usbhost_device_t;
typedef struct box_usbhost_device_watcher box_usbhost_device_watcher_t;

bool box_usbhost_copy_devices(box_usbhost_device_list_t *out, char **error_out);
void box_usbhost_device_list_free(box_usbhost_device_list_t *list);
box_usbhost_device_watcher_t *box_usbhost_device_watcher_create(uintptr_t ref, char **error_out);
void box_usbhost_device_watcher_destroy(box_usbhost_device_watcher_t *watcher);

box_usbhost_device_t *box_usbhost_device_open(uint64_t registry_id, bool capture, box_usbhost_device_info_t *info_out, int32_t *status_out, char **error_out);
void box_usbhost_device_close(box_usbhost_device_t *device);
bool box_usbhost_device_control(box_usbhost_device_t *device, const uint8_t setup[8], uint8_t *data, size_t data_len, size_t *actual_out, int32_t *status_out, char **error_out);
bool box_usbhost_device_io(box_usbhost_device_t *device, uint8_t endpoint, uint8_t *data, size_t data_len, bool zero_packet, size_t *actual_out, int32_t *status_out, char **error_out);
bool box_usbhost_device_iso(box_usbhost_device_t *device, uint8_t endpoint, uint8_t *data, size_t data_len, int32_t start_frame, bool asap, box_usbhost_iso_packet_t *packets, size_t packet_count, size_t *actual_out, int32_t *status_out, char **error_out);
bool box_usbhost_device_abort_endpoint(box_usbhost_device_t *device, uint8_t endpoint, char **error_out);

void box_usbhost_free_error(char *error);

extern void box_usbip_darwin_usb_event(uintptr_t ref);
