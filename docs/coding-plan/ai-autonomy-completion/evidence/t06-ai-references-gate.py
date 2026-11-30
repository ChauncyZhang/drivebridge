import os,sys,pathlib,hashlib,json,subprocess,time
root=pathlib.Path.cwd(); work=root/'.superpowers/sdd/development-ai-autonomy-completion'; mode=sys.argv[1]
manifest=json.loads((work/'task-6-ai-references-frozen-source.json').read_text())
def frozen():
 return all(hashlib.sha256((root/p).read_bytes()).hexdigest()==h for p,h in manifest.items())
assert frozen()
env=os.environ.copy()
env['DRIVEBRIDGE_TEST_OLD_HISTORY_BINARY']=str(work/'old-history-reader.test')
env['DRIVEBRIDGE_TEST_OLD_STORE_BINARY']=str(work/'old-store-reader.test')
if mode=='full':
 commands=[['go','test','-count=1','-json','./internal/bridge/...','./cmd/feishu/...','./vfs/...']]
elif mode=='race':
 commands=[['go','test','-race','-count=1','-json','./internal/bridge/store','./internal/bridge/history','./internal/bridge/sync']]
elif mode=='compile':
 commands=[]
 for target in ['windows','linux']:
  commands.append(['go','test','-c','-o',str(work/('ai-references-store-'+target+'.test')),'./internal/bridge/store'])
else: raise ValueError(mode)
results=[]
for index,cmd in enumerate(commands):
 runenv=env.copy()
 label=mode if mode!='compile' else ['windows','linux'][index]+'-compile'
 if mode=='compile': runenv.update(GOOS=['windows','linux'][index],GOARCH='amd64',CGO_ENABLED='0')
 prefix=work/('task-6-ai-references-'+label)
 started=time.monotonic()
 with open(str(prefix)+'.log','w') as output: result=subprocess.run(cmd,env=runenv,stdout=output,stderr=subprocess.STDOUT)
 pathlib.Path(str(prefix)+'.exit').write_text(str(result.returncode)+'\n')
 assert frozen(), 'frozen source changed during gate'
 counts={}; failed=[]; skipped=[]; packages=[]
 if mode!='compile':
  for line in pathlib.Path(str(prefix)+'.log').read_text().splitlines():
   try: row=json.loads(line)
   except ValueError: continue
   action=row.get('Action'); test=row.get('Test','')
   if action in ['pass','fail','skip'] and test and '/' not in test: counts[action]=counts.get(action,0)+1
   if action=='fail': failed.append(row)
   if action=='skip' and test: skipped.append(row.get('Package','')+':'+test)
   if not test and action in ['pass','fail']: packages.append({k:row[k] for k in ['Package','Action','Elapsed'] if k in row})
 summary=dict(command=cmd,exit=result.returncode,seconds=round(time.monotonic()-started,3),frozen=True,counts=counts,failed=failed,skipped=skipped,packages=packages)
 pathlib.Path(str(prefix)+'.summary.json').write_text(json.dumps(summary,indent=2)+'\n')
 print(json.dumps(summary),flush=True); results.append(result.returncode)
sys.exit(1 if any(results) else 0)
