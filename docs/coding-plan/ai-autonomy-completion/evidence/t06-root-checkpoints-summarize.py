import hashlib,json,subprocess
from pathlib import Path
base=Path('.superpowers/sdd/development-ai-autonomy-completion')
def summarize(label):
 p=base/f't06-root-checkpoints-{label}.jsonl'; rows=[]; nonjson=[]
 for line in p.read_text().splitlines():
  try:rows.append(json.loads(line))
  except ValueError:nonjson.append(line)
 summary={'log':p.name,'main_pass':sum(r.get('Action')=='pass' and bool(r.get('Test')) and '/' not in r.get('Test','') for r in rows),'main_skip':sum(r.get('Action')=='skip' and bool(r.get('Test')) and '/' not in r.get('Test','') for r in rows),'failures':[r.get('Test',r.get('Package')) for r in rows if r.get('Action')=='fail'],'skipped':[{'package':r.get('Package'),'test':r.get('Test')} for r in rows if r.get('Action')=='skip' and r.get('Test') and '/' not in r['Test']],'packages':{r['Package']:r.get('Elapsed') for r in rows if r.get('Action')=='pass' and not r.get('Test')},'race_warnings':sum('WARNING: DATA RACE' in r.get('Output','') for r in rows),'nonjson_lines':nonjson}
 exitfile=base/f't06-root-checkpoints-{label}.exit'
 if exitfile.exists():summary['exit']=int(exitfile.read_text().strip())
 (base/f't06-root-checkpoints-{label}-summary.json').write_text(json.dumps(summary,indent=2)+'\n')
 return summary
for label in ['full','race','search-reproduce','search-diagnostic','search-drained','process-component','process-component-canonical']:
 summarize(label)
final={name:summarize(name) for name in ['final-full','final-race']}
assert all(s.get('exit')==0 and not s['failures'] and not s['race_warnings'] for s in final.values()),final
frozen=json.loads((base/'t06-root-checkpoints-final-frozen-source.json').read_text())
assert all(hashlib.sha256(Path(p).read_bytes()).hexdigest()==h for p,h in frozen['files'].items())
assert all(hashlib.sha256(Path(p).read_bytes()).hexdigest()==h for p,h in frozen['unchanged_production_controls'].items())
assert hashlib.sha256(Path('docs/coding-plan/ai-autonomy-completion/design.md').read_bytes()).hexdigest()==frozen['design_sha256']
compile_results=json.loads((base/'t06-root-checkpoints-final-compile.json').read_text())
assert all(r['exit']==0 for r in compile_results)
original_main=subprocess.check_output(['git','-C','/Users/rrong/Documents/perf/projects/drivebridge','rev-parse','HEAD'],text=True).strip()
assert original_main=='f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca'
result={'base_commit':frozen['base_commit'],'source_files':frozen['files'],'unchanged_production_controls':frozen['unchanged_production_controls'],'design_sha256':frozen['design_sha256'],'gates':{n:{k:v for k,v in s.items() if k not in ['skipped','nonjson_lines']} for n,s in final.items()},'cross_compilation':compile_results,'original_main':original_main,'full_goal_status':'active; T04/T06 open, T07-T12 pending','native_cloud_model':'unverified; no actual requests or install'}
(base/'t06-root-checkpoints-final-verification.json').write_text(json.dumps(result,indent=2)+'\n')
print(json.dumps({n:{'main_pass':s['main_pass'],'main_skip':s['main_skip'],'exit':s['exit']} for n,s in final.items()},indent=2))
