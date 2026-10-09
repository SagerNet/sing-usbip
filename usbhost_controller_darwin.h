#pragma once

#include "usbhost_darwin.h"

#include <IOUSBHost/IOUSBHost.h>

typedef struct box_usbhost_controller box_usbhost_controller_t;
typedef struct box_usbhost_device_sm box_usbhost_device_sm_t;
typedef struct box_usbhost_endpoint_sm box_usbhost_endpoint_sm_t;

box_usbhost_controller_t *box_usbhost_controller_create(uintptr_t ref, uint8_t port_count, uint32_t speed, char **error_out);
void box_usbhost_controller_destroy(box_usbhost_controller_t *controller);
bool box_usbhost_controller_respond(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, int status, char **error_out);
bool box_usbhost_controller_respond_frame(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, int status, uint64_t frame, uint64_t timestamp, char **error_out);
bool box_usbhost_port_respond(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, int status, bool powered, bool connected, uint32_t speed, char **error_out);
box_usbhost_device_sm_t *box_usbhost_device_sm_create(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, char **error_out);
void box_usbhost_device_sm_destroy(box_usbhost_device_sm_t *device);
bool box_usbhost_device_sm_respond(box_usbhost_device_sm_t *device, const IOUSBHostCIMessage *command, int status, char **error_out);
bool box_usbhost_device_sm_respond_create(box_usbhost_device_sm_t *device, const IOUSBHostCIMessage *command, int status, uint8_t device_address, char **error_out);
box_usbhost_endpoint_sm_t *box_usbhost_endpoint_sm_create(box_usbhost_controller_t *controller, const IOUSBHostCIMessage *command, char **error_out);
void box_usbhost_endpoint_sm_destroy(box_usbhost_endpoint_sm_t *endpoint);
bool box_usbhost_endpoint_sm_inspect(box_usbhost_endpoint_sm_t *endpoint, const IOUSBHostCIMessage *command, char **error_out);
bool box_usbhost_endpoint_sm_halted(box_usbhost_endpoint_sm_t *endpoint);
bool box_usbhost_endpoint_sm_respond(box_usbhost_endpoint_sm_t *endpoint, const IOUSBHostCIMessage *command, int status, char **error_out);
bool box_usbhost_endpoint_sm_process_doorbell(box_usbhost_endpoint_sm_t *endpoint, uint32_t doorbell, char **error_out);
const IOUSBHostCIMessage *box_usbhost_endpoint_sm_current_transfer(box_usbhost_endpoint_sm_t *endpoint);
bool box_usbhost_endpoint_sm_complete(box_usbhost_endpoint_sm_t *endpoint, const IOUSBHostCIMessage *message, int status, size_t transfer_length, char **error_out);

uint8_t box_usbhost_ci_message_type(const IOUSBHostCIMessage *message);
uint8_t box_usbhost_ci_message_status(const IOUSBHostCIMessage *message);
bool box_usbhost_ci_message_valid(const IOUSBHostCIMessage *message);
bool box_usbhost_ci_message_no_response(const IOUSBHostCIMessage *message);
uint8_t box_usbhost_ci_message_device_address(const IOUSBHostCIMessage *message);
uint8_t box_usbhost_ci_message_endpoint_address(const IOUSBHostCIMessage *message);
uint8_t box_usbhost_ci_command_root_port(const IOUSBHostCIMessage *message);
uint64_t box_usbhost_ci_setup_data(const IOUSBHostCIMessage *message);
uint32_t box_usbhost_ci_normal_length(const IOUSBHostCIMessage *message);
void *box_usbhost_ci_normal_buffer(const IOUSBHostCIMessage *message);
uint32_t box_usbhost_ci_iso_length(const IOUSBHostCIMessage *message);
void *box_usbhost_ci_iso_buffer(const IOUSBHostCIMessage *message);
uint8_t box_usbhost_ci_iso_asap(const IOUSBHostCIMessage *message);
uint8_t box_usbhost_ci_iso_frame(const IOUSBHostCIMessage *message);
bool box_usbhost_ci_endpoint_descriptor(const IOUSBHostCIMessage *message, uint8_t *transfer_type_out, uint8_t *interval_out);
uint64_t box_usbhost_now(void);

extern void box_usbip_darwin_controller_command(uintptr_t ref, IOUSBHostCIMessage message);
extern void box_usbip_darwin_controller_doorbell(uintptr_t ref, uint32_t doorbell);
extern void box_usbip_darwin_controller_exception(uintptr_t ref, uintptr_t code);
