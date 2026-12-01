from pathlib import Path
import subprocess,re,json,urllib.request,urllib.parse,http.cookiejar,urllib.error
STATE=Path('/Users/rrong/Library/Application Support/DriveBridge AI Test')
BINARY=Path('/Users/rrong/Applications/DriveBridge AI Test/.payload/bin/drivebridge')
MOUNT='98287aa7-2aa0-4d6f-8ac0-1634ad02253c'
class LocalAPI:
 def __init__(self):
  out=subprocess.run([str(BINARY),'feishu','gui','--bridge-config',str(STATE/'config.json'),'--no-open-browser'],stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=10,check=True)
  u=urllib.parse.urlsplit(re.search(r'http://127\.0\.0\.1:[0-9]+/[^\s]*',out.stdout.decode()).group(0));self.base=u.scheme+'://'+u.netloc
  self.client=urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
  self.csrf=None
  self.csrf=self.req('/api/session','POST',{'bootstrap':urllib.parse.parse_qs(u.fragment)['bootstrap'][0]})['csrf']
 def req(self,path,method='GET',body=None):
  h={'Origin':self.base}
  if body is not None:h['Content-Type']='application/json'
  if self.csrf:h['X-CSRF-Token']=self.csrf
  r=urllib.request.Request(self.base+path,method=method,data=json.dumps(body).encode() if body is not None else None,headers=h)
  try:
   with self.client.open(r,timeout=45) as response:return json.load(response)
  except urllib.error.HTTPError as e:
   safe=json.load(e);raise RuntimeError(str(e.code)+' '+safe.get('code','')+' '+safe.get('message',''))
