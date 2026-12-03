"""Add spec.compliance to the hand-maintained Organization schema and chart copy."""
import json
from pathlib import Path
p=Path('config/crd/aep.aenix.io_organizations.yaml')
d=json.loads(p.read_text())
props=d['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']['spec']['properties']
duration={'type':'string','maxLength':16,'pattern':r'^([0-9]+h)?([0-9]+m)?$'}
quantity={'type':'object','additionalProperties':{'anyOf':[{'type':'integer'},{'type':'string'}],'x-kubernetes-int-or-string':True,'pattern':r'^(\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))))?$'}}
repo={'type':'string','maxLength':512,'pattern':r'^[a-zA-Z0-9][a-zA-Z0-9.-]*(:[0-9]+)?(/[a-z0-9._-]+)+$'}
props['compliance']={'type':'object',
 'description':'Compliance scanning: a pinned trivy-operator per tier and kube-bench CIS runs on tier worker nodes (docs/compliance.md).',
 'properties':{'tiers':{'type':'array','maxItems':2,'x-kubernetes-list-type':'map','x-kubernetes-list-map-keys':['tier'],
  'items':{'type':'object','required':['tier'],'properties':{
   'tier':{'type':'string','enum':['nonprod','prod']},
   'trivy':{'type':'object','required':['enabled'],'description':'Workload image vulnerability and configuration scans.','properties':{
     'enabled':{'type':'boolean'},
     'schedule':dict(duration,description='Report validity before a rescan, 1h..168h; default 24h.'),
     'severities':{'type':'array','maxItems':5,'x-kubernetes-list-type':'set','items':{'type':'string','enum':['CRITICAL','HIGH','MEDIUM','LOW','UNKNOWN']}},
     'resources':{'type':'object','description':'Scan job container resources.','properties':{'limits':quantity,'requests':quantity}},
     'concurrentScans':{'type':'integer','format':'int32','minimum':1,'maximum':10},
     'dbRepository':dict(repo,description='Vulnerability database repository, normally the AEP mirror.'),
     'javaDbRepository':dict(repo,description='Java index database repository, normally the AEP mirror.')}},
   'cis':{'type':'object','required':['enabled'],'description':'kube-bench runs on worker nodes; hosted control-plane sections are not assessed.','properties':{
     'enabled':{'type':'boolean'},
     'benchmark':{'type':'string','maxLength':32,'pattern':r'^[a-z]+-[0-9]+(\.[0-9]+)*$'},
     'schedule':dict(duration,description='Interval between runs, 1h..720h; default 24h.')}}}}}}}
text=json.dumps(d,indent=2)+'\n'
p.write_text(text)
Path('charts/aep-operator/crds/aep.aenix.io_organizations.yaml').write_text(text)
