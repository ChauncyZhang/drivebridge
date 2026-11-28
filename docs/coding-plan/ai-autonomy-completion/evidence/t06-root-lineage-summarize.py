import hashlib,json,subprocess
from pathlib import Path
base=Path('.superpowers/sdd/development-ai-autonomy-completion')
def summary(label):
 p=base/f't06-root-lineage-{label}.jsonl';rows=[];nonjson=[]
 for l in p.read_text().splitlines():
  try:rows.append(json.loads(l))
  except ValueError:nonjson.append(l)
 result={'log':p.name,'main_pass':sum(r.get('Action')=='pass' and bool(r.get('Test')) and '/' not in r.get('Test','') for r in rows),'main_skip':sum(r.get('Action')=='skip' and bool(r.get('Test')) and '/' not in r.get('Test','') for r in rows),'failures':[r.get('Test',r.get('Package')) for r in rows if r.get('Action')=='fail'],'skipped':[{'package':r.get('Package'),'test':r.get('Test')} for r in rows if r.get('Action')=='skip' and bool(r.get('Test')) and '/' not in r.get('Test','')],'packages':{r['Package']:r.get('Elapsed') for r in rows if r.get('Action')=='pass' and not r.get('Test')},'race_warnings':sum('WARNING: DATA RACE' in r.get('Output','') for r in rows),'nonjson_lines':nonjson}
 e=base/f't06-root-lineage-{label}.exit'
 if e.exists():result['exit']=int(e.read_text().strip())
 (base/f't06-root-lineage-{label}-summary.json').write_text(json.dumps(result,indent=2)+'\n')
 return result
for label in ['red','source-migration-red','copy-red','head-copy-red','owner-coverage-red','legacy-owner-red','final-components','old-schema-one']:
 summary(label)
gates={n:summary(n) for n in ['full','race']}
assert all(g.get('exit')==0 and not g['failures'] and not g['race_warnings'] for g in gates.values()),gates
frozen=json.loads((base/'t06-root-lineage-frozen-source.json').read_text())
assert all(hashlib.sha256(Path(p).read_bytes()).hexdigest()==h for p,h in frozen['files'].items())
assert all(hashlib.sha256(Path(p).read_bytes()).hexdigest()==h for p,h in frozen['unchanged_controls'].items())
assert hashlib.sha256(Path('docs/coding-plan/ai-autonomy-completion/design.md').read_bytes()).hexdigest()==frozen['design_sha256']
compile_results=json.loads((base/'t06-root-lineage-compile.json').read_text());assert all(r['exit']==0 for r in compile_results)
original_main=subprocess.check_output(['git','-C','/Users/rrong/Documents/perf/projects/drivebridge','rev-parse','HEAD'],text=True).strip();assert original_main=='f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca'
verification={'base_commit':frozen['base_commit'],'source_files':frozen['files'],'unchanged_controls':frozen['unchanged_controls'],'design_sha256':frozen['design_sha256'],'gates':{n:{k:v for k,v in s.items() if k not in ['skipped','nonjson_lines']} for n,s in gates.items()},'cross_compilation':compile_results,'original_main':original_main,'goal_status':'active; T04/T06 open and T07-T12 pending','real_model_cloud_native':'unverified; no actual request or installation'}
(base/'t06-root-lineage-final-verification.json').write_text(json.dumps(verification,indent=2)+'\n')
print(json.dumps({n:{'main_pass':s['main_pass'],'main_skip':s['main_skip'],'exit':s['exit']} for n,s in gates.items()},indent=2))
