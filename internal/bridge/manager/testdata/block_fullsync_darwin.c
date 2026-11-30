/* Loaded only into an owned, timeout-bounded test child. Delay a real
 * FULLFSYNC until GC can finish and release the filesystem operation. */
#include <sys/types.h>
#include <sys/stat.h>
#include <sys/param.h>
#include <fcntl.h>
#include <unistd.h>
#include <stdlib.h>
#include <stdio.h>
#include <stdint.h>
#include <stdarg.h>
#include <string.h>
static int owned_fcntl(int fd, int cmd, ...) {
 va_list ap; va_start(ap,cmd); intptr_t arg=va_arg(ap,intptr_t); va_end(ap);
 int (*original)(int,int,...)=fcntl;
 const char *root=getenv("DRIVEBRIDGE_OWNED_SYNC_ROOT");
 if(cmd==F_FULLFSYNC && root) {
  char file[MAXPATHLEN];
  if(original(fd,F_GETPATH,file)==0 && strncmp(file,root,strlen(root))==0 && file[strlen(root)]=='/' && strstr(file,"/.state-")) {
   char entered[MAXPATHLEN],release[MAXPATHLEN];
   snprintf(entered,sizeof(entered),"%s/entered",root); snprintf(release,sizeof(release),"%s/release",root);
   int event=open(entered,O_WRONLY|O_CREAT|O_TRUNC,0600); if(event>=0)close(event);
   while(access(release,F_OK)!=0)usleep(1000);
  }
 }
 return original(fd,cmd,arg);
}
__attribute__((used)) static struct { const void *replacement; const void *replacee; } hook
 __attribute__((section("__DATA,__interpose"))) = { (const void *)&owned_fcntl,(const void *)&fcntl };
