// The iOS SDK ships neither headers nor a link stub for IOUSBHost.framework,
// which exists on iOS as /System/Library/PrivateFrameworks/IOUSBHost.framework.
// Declarations below mirror the macOS SDK; classes are resolved at runtime.

#import <Foundation/Foundation.h>
#import <IOKit/IOKitLib.h>
#import <libkern/OSByteOrder.h>

#define USBToHost16 OSSwapLittleToHostInt16

#define kUSBHostMatchingPropertyVendorID "idVendor"
#define kUSBHostMatchingPropertyProductID "idProduct"
#define kUSBHostMatchingPropertyDeviceClass "bDeviceClass"
#define kUSBHostMatchingPropertyDeviceSubClass "bDeviceSubClass"
#define kUSBHostMatchingPropertyDeviceProtocol "bDeviceProtocol"
#define kUSBHostMatchingPropertyDeviceReleaseNumber "bcdDevice"
#define kUSBHostMatchingPropertyInterfaceClass "bInterfaceClass"
#define kUSBHostMatchingPropertyInterfaceSubClass "bInterfaceSubClass"
#define kUSBHostMatchingPropertyInterfaceProtocol "bInterfaceProtocol"
#define kUSBHostMatchingPropertyInterfaceNumber "bInterfaceNumber"
#define kUSBHostMatchingPropertySpeed "USBSpeed"
#define kUSBHostPropertyLocationID "locationID"
#define kUSBHostDevicePropertySerialNumberString "kUSBSerialNumberString"
#define kUSBHostDevicePropertyCurrentConfiguration "kUSBCurrentConfiguration"
#define kUSBHostDevicePropertyAddress "kUSBAddress"
#define kUSBHostDevicePropertyProductString "kUSBProductString"
#define kUSBHostDevicePropertyNumConfigs "bNumConfigurations"

enum {
	kIOUSBHostConnectionSpeedNone = 0,
	kIOUSBHostConnectionSpeedFull = 1,
	kIOUSBHostConnectionSpeedLow = 2,
	kIOUSBHostConnectionSpeedHigh = 3,
	kIOUSBHostConnectionSpeedSuper = 4,
	kIOUSBHostConnectionSpeedSuperPlus = 5,
	kIOUSBHostConnectionSpeedSuperPlusBy2 = 6,
};

enum {
	kIOUSBDescriptorTypeDevice = 1,
	kIOUSBDescriptorSizeDevice = 18,
};

enum {
	kIOUSBEndpointDescriptorNumber = 0x0f,
	kIOUSBEndpointDescriptorDirection = 0x80,
	kIOUSBEndpointDescriptorDirectionOut = 0,
	kIOUSBEndpointDescriptorDirectionIn = 0x80,
};

enum {
	kIOUSBDeviceRequestDirectionMask = 0x80,
	kIOUSBDeviceRequestDirectionOut = 0,
	kIOUSBDeviceRequestDirectionIn = 0x80,
	kIOUSBDeviceRequestTypeMask = 0x60,
	kIOUSBDeviceRequestTypeStandard = 0,
	kIOUSBDeviceRequestRecipientMask = 0x1f,
	kIOUSBDeviceRequestRecipientDevice = 0,
	kIOUSBDeviceRequestRecipientInterface = 1,
	kIOUSBDeviceRequestRecipientEndpoint = 2,
};

enum {
	kIOUSBDeviceRequestClearFeature = 1,
	kIOUSBDeviceRequestSetConfiguration = 9,
	kIOUSBDeviceRequestSetInterface = 11,
};

enum {
	IOUSBEndpointFeatureSelectorStall = 0,
};

typedef struct IOUSBDescriptorHeader {
	uint8_t bLength;
	uint8_t bDescriptorType;
} __attribute__((packed)) IOUSBDescriptorHeader;

typedef IOUSBDescriptorHeader IOUSBDescriptor;

typedef struct IOUSBDeviceDescriptor {
	uint8_t bLength;
	uint8_t bDescriptorType;
	uint16_t bcdUSB;
	uint8_t bDeviceClass;
	uint8_t bDeviceSubClass;
	uint8_t bDeviceProtocol;
	uint8_t bMaxPacketSize0;
	uint16_t idVendor;
	uint16_t idProduct;
	uint16_t bcdDevice;
	uint8_t iManufacturer;
	uint8_t iProduct;
	uint8_t iSerialNumber;
	uint8_t bNumConfigurations;
} __attribute__((packed)) IOUSBDeviceDescriptor;

typedef struct IOUSBInterfaceDescriptor {
	uint8_t bLength;
	uint8_t bDescriptorType;
	uint8_t bInterfaceNumber;
	uint8_t bAlternateSetting;
	uint8_t bNumEndpoints;
	uint8_t bInterfaceClass;
	uint8_t bInterfaceSubClass;
	uint8_t bInterfaceProtocol;
	uint8_t iInterface;
} __attribute__((packed)) IOUSBInterfaceDescriptor;

typedef struct IOUSBDeviceRequest {
	uint8_t bmRequestType;
	uint8_t bRequest;
	uint16_t wValue;
	uint16_t wIndex;
	uint16_t wLength;
} __attribute__((packed)) IOUSBDeviceRequest;

typedef struct IOUSBHostIsochronousTransaction {
	IOReturn status;
	uint32_t requestCount;
	uint32_t offset;
	uint32_t completeCount;
	uint64_t timeStamp;
	uint32_t options;
} __attribute__((packed)) IOUSBHostIsochronousTransaction;

typedef NS_OPTIONS(NSUInteger, IOUSBHostObjectInitOptions) {
	IOUSBHostObjectInitOptionsNone = 0,
};

typedef NS_ENUM(NSUInteger, IOUSBHostAbortOption) {
	IOUSBHostAbortOptionAsynchronous = 0,
	IOUSBHostAbortOptionSynchronous = 1,
};

typedef NS_OPTIONS(UInt32, IOUSBHostIsochronousTransferOptions) {
	IOUSBHostIsochronousTransferOptionsNone = 0,
};

NS_ASSUME_NONNULL_BEGIN

@class IOUSBHostObject;
@class IOUSBHostPipe;

typedef void (^IOUSBHostInterestHandler)(IOUSBHostObject *hostObject, uint32_t messageType, void *_Nullable messageArgument);

@interface IOUSBHostObject : NSObject
- (nullable instancetype)initWithIOService:(io_service_t)ioService
                                   options:(IOUSBHostObjectInitOptions)options
                                     queue:(nullable dispatch_queue_t)queue
                                     error:(NSError *_Nullable *_Nullable)error
                           interestHandler:(nullable IOUSBHostInterestHandler)interestHandler;
- (void)destroy;
@property(readonly) io_service_t ioService;
@property(readonly) NSUInteger deviceAddress;
- (BOOL)sendDeviceRequest:(IOUSBDeviceRequest)request
                     data:(nullable NSMutableData *)data
         bytesTransferred:(nullable NSUInteger *)bytesTransferred
        completionTimeout:(NSTimeInterval)completionTimeout
                    error:(NSError *_Nullable *_Nullable)error;
- (BOOL)abortDeviceRequestsWithOption:(IOUSBHostAbortOption)option error:(NSError *_Nullable *_Nullable)error;
- (nullable const IOUSBDescriptor *)descriptorWithType:(int)type
                                                length:(NSUInteger *)length
                                                 index:(NSUInteger)index
                                            languageID:(NSUInteger)languageID
                                                 error:(NSError *_Nullable *_Nullable)error;
@end

@interface IOUSBHostDevice : IOUSBHostObject
+ (CFMutableDictionaryRef)createMatchingDictionaryWithVendorID:(nullable NSNumber *)vendorID
                                                     productID:(nullable NSNumber *)productID
                                                     bcdDevice:(nullable NSNumber *)bcdDevice
                                                   deviceClass:(nullable NSNumber *)deviceClass
                                                deviceSubclass:(nullable NSNumber *)deviceSubclass
                                                deviceProtocol:(nullable NSNumber *)deviceProtocol
                                                         speed:(nullable NSNumber *)speed
                                                productIDArray:(nullable NSArray *)productIDArray;
- (BOOL)configureWithValue:(NSUInteger)value matchInterfaces:(BOOL)matchInterfaces error:(NSError *_Nullable *_Nullable)error;
@end

@interface IOUSBHostInterface : IOUSBHostObject
@property(readonly) const IOUSBInterfaceDescriptor *interfaceDescriptor;
- (nullable IOUSBHostPipe *)copyPipeWithAddress:(NSUInteger)address error:(NSError *_Nullable *_Nullable)error;
- (BOOL)selectAlternateSetting:(NSUInteger)alternateSetting error:(NSError *_Nullable *_Nullable)error;
@end

// Prefix of IOUSBHostIOSourceDescriptors used to read the active pipe.
typedef struct {
    uint16_t bcdUSB;
    struct __attribute__((packed)) {
        uint8_t bLength, bDescriptorType, bEndpointAddress, bmAttributes;
        uint16_t wMaxPacketSize;
        uint8_t bInterval;
    } descriptor;
} BoxUSBPipeDescriptors;

@interface IOUSBHostPipe : NSObject
@property(readonly) IOUSBHostInterface *hostInterface;
@property(readonly) const BoxUSBPipeDescriptors *descriptors;
- (BOOL)sendIORequestWithData:(nullable NSMutableData *)data
             bytesTransferred:(nullable NSUInteger *)bytesTransferred
            completionTimeout:(NSTimeInterval)completionTimeout
                        error:(NSError *_Nullable *_Nullable)error;
- (BOOL)sendIORequestWithData:(nullable NSMutableData *)data
              transactionList:(IOUSBHostIsochronousTransaction *)transactionList
         transactionListCount:(NSUInteger)transactionListCount
             firstFrameNumber:(uint64_t)firstFrameNumber
                      options:(IOUSBHostIsochronousTransferOptions)options
                        error:(NSError *_Nullable *_Nullable)error;
- (BOOL)clearStallWithError:(NSError *_Nullable *_Nullable)error;
- (BOOL)abortWithOption:(IOUSBHostAbortOption)option error:(NSError *_Nullable *_Nullable)error;
@end

NS_ASSUME_NONNULL_END
