#import <Foundation/Foundation.h>

void box_set_error_string(char **error_out, NSString *message);
void box_set_error_from_nserror(char **error_out, NSString *prefix, NSError *error);
void box_usbhost_drain_and_release_queue(void **queue_slot);
