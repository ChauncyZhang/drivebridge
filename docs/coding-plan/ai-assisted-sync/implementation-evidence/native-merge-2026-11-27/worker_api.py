import json,urllib.request,urllib.parse
from local_api import STATE,MOUNT
class WorkerAPI:
 def __init__(self):
  root=STATE/'state/mounts'/MOUNT;ep=json.loads((root/'ipc.json').read_text())
  assert ep['config_file']==str(STATE/'config.json') and ep['mount_id']==MOUNT and ep['key_ref']=='ipc.key'
  url=urllib.parse.urlsplit(ep['address']);assert url.scheme=='http' and url.hostname=='127.0.0.1' and not url.path and not url.query and not url.fragment
  self.ep=ep;self.key=(root/'ipc.key').read_text();assert len(self.key)==64
  class NoRedirect(urllib.request.HTTPRedirectHandler):
   def redirect_request(self,*a,**k):return None
  self.client=urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect())
 def req(self,path,body=None):
  h={'Authorization':'Bearer '+self.key,'X-DriveBridge-Instance':self.ep['instance_id'],'Content-Type':'application/json'}
  req=urllib.request.Request(self.ep['address']+path,method='GET' if body is None else 'POST',data=None if body is None else json.dumps(body).encode(),headers=h)
  with self.client.open(req,timeout=45) as r:out=json.load(r)
  assert out['pid']==self.ep['pid'] and out['instance_id']==self.ep['instance_id'] and out['mount_id']==MOUNT and out['config_file']==str(STATE/'config.json')
  assert not out.get('error'),'Scoped worker operation failed'
  return out['data']
