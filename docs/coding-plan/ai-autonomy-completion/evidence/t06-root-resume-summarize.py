import hashlib,json,subprocess
from pathlib import Path
base=Path('.superpowers/sdd/development-ai-autonomy-completion')
def summary(label):
 p=base/f't06-root-resume-{label}.jsonl';rows=[];nonjson=[]
 for l in p.read_text().splitlines():
  try:rows.append(json.loads(l))
  except ValueError:nonjson.append(l)
 s={'log':p.name,'main_pass':sum(r.get('Action')=='pass' and bool(r.get('Test')) and '/' not in r.get('Test','') for r in rows),'main_skip':sum(r.get('Action')=='skip' and bool(r.get('Test')) and '/' not in r.get('Test','') for r in rows),'failures':[r.get('Test',r.get('Package')) for r in rows if r.get('Action')=='fail'],'skipped':[{'package':r.get('Package'),'test':r.get('Test')} for r in rows if r.get('Action')=='skip' and bool(r.get('Test')) and '/' not in r.get('Test','')],'packages':{r['Package']:r.get('Elapsed') for r in rows if r.get('Action')=='pass' and not r.get('Test')},'race_warnings':sum('WARNING: DATA RACE' in r.get('Output','') for r in rows),'nonjson_lines':nonjson}
 e=base/f't06-root-resume-{label}.exit'
 if e.exists():s['exit']=int(e.read_text().strip())
 (base/f't06-root-resume-{label}-summary.json').write_text(json.dumps(s,indent=2)+'\n');return s
for label in ['red','object-witness-red','final-components','old-schema-one','compatible-final','full','race','ready-reproduce','ready-pressure-diagnostic','ready-metadata-pressure']:
 summary(label)
gates={n:summary(n) for n in ['isolated-full','isolated-race']}
assert all(g.get('exit')==0 and not g['failures'] and not g['race_warnings'] for g in gates.values()),gates
f=json.loads((base/'t06-root-resume-frozen-source.json').read_text())
assert all(hashlib.sha256(Path(p).read_bytes()).hexdigest()==h for p,h in f['files'].items())
assert all(hashlib.sha256(Path(p).read_bytes()).hexdigest()==h for p,h in f['unchanged_controls'].items())
assert hashlib.sha256(Path('docs/coding-plan/ai-autonomy-completion/design.md').read_bytes()).hexdigest()==f['design_sha256']
compile_results=json.loads((base/'t06-root-resume-compile.json').read_text());assert all(r['exit']==0 for r in compile_results)
main=subprocess.check_output(['git','-C','/Users/rrong/Documents/perf/projects/drivebridge','rev-parse','HEAD'],text=True).strip();assert main=='f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca'
verification={'base_commit':f['base_commit'],'source_files':f['files'],'unchanged_controls':f['unchanged_controls'],'design_sha256':f['design_sha256'],'gates':{n:{k:v for k,v in s.items() if k not in ['skipped','nonjson_lines']} for n,s in gates.items()},'cross_compilation':compile_results,'original_main':main,'goal_status':'active; T04/T06 open and T07-T12 pending','real_model_cloud_native':'unverified; no actual request or installation','known_limitations':['Initial overlapping full suites had two original 2s startup fixture timeouts; targeted and pressure repeats did not reproduce. No root cause or production fix claimed. Original timeouts and startup code unchanged; final heavy suites executed sequentially. Final native/performance acceptance still required.']}
(base/'t06-root-resume-final-verification.json').write_text(json.dumps(verification,indent=2)+'\n')
print(json.dumps({n:{'main_pass':s['main_pass'],'main_skip':s['main_skip'],'exit':s['exit']} for n,s in gates.items()},indent=2))
