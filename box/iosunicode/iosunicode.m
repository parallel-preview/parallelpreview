// Inject UTF-16 Unicode HID events into an iOS simulator's focused input field.
// The executable is copied only into the device lease user's work directory.
#import <Foundation/Foundation.h>
#import <CoreFoundation/CoreFoundation.h>
#import <mach/mach_time.h>
#import <dlfcn.h>
#import <stdint.h>
#import <unistd.h>

typedef struct __IOHIDEvent *HIDEvent;
typedef struct __IOHIDEventSystemClient *HIDClient;
typedef HIDEvent (*CreateUnicode)(CFAllocatorRef,uint64_t,const uint8_t *,uint32_t,uint32_t,uint32_t);
typedef HIDClient (*CreateClient)(CFAllocatorRef);
typedef void (*Dispatch)(HIDClient,HIDEvent);
typedef void (*SetField)(HIDEvent,uint32_t,int32_t);
typedef void (*SetSender)(HIDEvent,uint64_t);
int main(int argc, char **argv) {
 @autoreleasepool {
  if (argc!=2) return 2;
  NSData *raw=[[NSData alloc] initWithBase64EncodedString:[NSString stringWithUTF8String:argv[1]] options:0];
  NSString *s=raw ? [[NSString alloc] initWithData:raw encoding:NSUTF8StringEncoding] : nil;
  if(!s || !s.length) return 2;
  void *h=dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", RTLD_NOW);
  if(!h){fprintf(stderr,"dlopen: %s\n",dlerror());return 3;}
  CreateUnicode create=(CreateUnicode)dlsym(h,"IOHIDEventCreateUnicodeEvent");
  CreateClient clientNew=(CreateClient)dlsym(h,"IOHIDEventSystemClientCreate");
  Dispatch dispatch=(Dispatch)dlsym(h,"IOHIDEventSystemClientDispatchEvent");
  SetField setField=(SetField)dlsym(h,"IOHIDEventSetIntegerValue");
  SetSender setSender=(SetSender)dlsym(h,"IOHIDEventSetSenderID");
  if(!create||!clientNew||!dispatch||!setField||!setSender){fprintf(stderr,"missing symbol %d%d%d%d%d\n",!!create,!!clientNew,!!dispatch,!!setField,!!setSender);return 3;}
  HIDClient client=clientNew(kCFAllocatorDefault);
  if(!client){fprintf(stderr,"HID client nil\n");return 4;}
  // A single Unicode HID event can be dropped when its payload is too large.
  // Keep each event to at most 64 UTF-16 code units and preserve surrogate pairs.
  for(NSUInteger i=0;i<s.length;){
   NSUInteger n=MIN((NSUInteger)64,s.length-i);
   if(i+n<s.length && n>1){
    unichar c=[s characterAtIndex:i+n-1];
    if(c>=0xD800 && c<=0xDBFF) n--;
   }
   NSString *chunk=[s substringWithRange:NSMakeRange(i,n)];
   NSData *payload=[chunk dataUsingEncoding:NSUTF16LittleEndianStringEncoding];
   if(!payload || payload.length==0){CFRelease(client);return 5;}
   HIDEvent ev=create(kCFAllocatorDefault,mach_absolute_time(),payload.bytes,(uint32_t)payload.length,1,0);
   if(!ev){fprintf(stderr,"HID event nil\n");CFRelease(client);return 5;}
   setField(ev,4,1);setSender(ev,0x8000000817319372ULL);
   dispatch(client,ev);
   CFRelease(ev);
   i+=n;
   if(i<s.length) usleep(20000);
  }
  CFRelease(client);puts("dispatched");return 0;
 }
}
