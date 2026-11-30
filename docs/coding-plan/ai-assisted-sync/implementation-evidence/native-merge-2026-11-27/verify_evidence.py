import json
from pathlib import Path
from local_api import LocalAPI, MOUNT
from worker_api import WorkerAPI
root=Path(__file__).parent
r=json.loads((root/'resumed-success.json').read_text());u=json.loads((root/'utf8-success.json').read_text())
for case in [r,u]:
 assert case['state']=='completed' and case['task']['state']=='completed'
 assert case['task']['completed']['final_snapshot'] and case['cloud_final']['matches_expected']
 assert 'amount 120' in case['cloud_final']['markdown']
 assert case['task'].get('proposal_retries',0)==0
assert r['resaves']==r['manual_retries']==r['manual_ai_acceptances']==0
assert u['post_conflict_resaves']==u['manual_ai_acceptances']==0 and u['initial_sync_triggers']==2
b={v['task_id']:v for v in map(json.loads,(root/'final-budgets.jsonl').read_text().splitlines())}
old=b['ce44c908-5041-4c7e-924e-ca79415e1290'];new=b[r['task']['id']];fresh=b[u['task']['id']]
assert old['cycle']==new['cycle'] and new['calls']==6 and fresh['calls']==2
assert new['capture']['expected']['generation']==2 and new['capture']['expected']['target']['job_id']=='4dc72432-8542-4d6e-b9cf-6f85dfe16d37'
api=LocalAPI();settings=api.req('/api/ai/settings');native=WorkerAPI().req('/status')
assert settings['secret_state']=='local_file' and settings['settings']['mode']=='auto'
assert settings['settings']['use_learned_rules'] and settings['settings']['allowed_mounts']==[MOUNT]
assert native['running'] and native['cloud_state']=='synced' and not native.get('last_error')
assert all(native.get(k,0)==0 for k in ['queued','inflight','conflicts','vfs_pending'])
print('PASS: two real docx F3 results and independent cloud matches; old job/generation preserved at capture; calls remain cumulative; current auto/local_file/synced queues0.')
