"""Update the hand-maintained Organization structural schema and chart copy."""
import json
from pathlib import Path
p=Path('config/crd/aep.aenix.io_organizations.yaml')
d=json.loads(p.read_text())
s=d['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']
props=s['spec']['properties']
ref={'type':'object','required':['name'],'properties':{'name':{'type':'string','minLength':1,'maxLength':253,'pattern':r'^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$'}}}
props['vcs']={'type':'object','required':['provider','url','credentialsSecretRef','readCredentialsSecretRef'],'properties':{
 'provider':{'type':'string','enum':['gitlab','github','gitea']},
 'url':{'type':'string','pattern':r'^https://[a-zA-Z0-9.-]+(:[0-9]+)?/?$'},
 'groupPath':{'type':'string','pattern':r'^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$'},
 'org':{'type':'string','pattern':r'^[a-zA-Z0-9_-]+$'},
 'ensureGroup':{'type':'boolean'},'credentialsSecretRef':ref,'readCredentialsSecretRef':ref,'caBundleSecretRef':ref},
 'x-kubernetes-validations':[
 {'rule':"self.readCredentialsSecretRef.name != self.credentialsSecretRef.name",'message':'Read and admin credentials must use separate Secrets'},
 {'rule':"self.provider == 'gitlab' ? has(self.groupPath) && !has(self.org) : has(self.org) && !has(self.groupPath)",'message':'Use groupPath for GitLab and org for GitHub/Gitea'},
 {'rule':"!has(self.ensureGroup) || !self.ensureGroup || self.provider == 'gitlab'",'message':'Only GitLab supports group creation'}]}
seg=r'[A-Za-z0-9_][A-Za-z0-9_.-]*'
props['gitops']={'type':'object','required':['repository'],
 'description':'Organization repository: OpenChoreo objects applied by Flux to the organization namespace on the control plane, for non-production only.',
 'properties':{
 'repository':{'type':'string','minLength':1,'maxLength':255,'pattern':'^'+seg+'(/'+seg+')*$','description':'Repository path inside spec.vcs groupPath (GitLab) or org (GitHub).'},
 'branch':{'type':'string','minLength':1,'maxLength':255,'pattern':'^'+seg+'(/'+seg+')*$','x-kubernetes-validations':[{'rule':"!self.contains('..') && !self.endsWith('.lock')",'message':'branch must be a valid Git branch name'}],'description':'Branch to follow; default main.'},
 'path':{'type':'string','maxLength':512,'pattern':r'^(\.?/?|(\./)?'+seg+'(/'+seg+')*/?)$','description':'Directory inside the repository; default the root.'},
 'interval':{'type':'string','maxLength':32,'pattern':r'^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$','description':'Fetch and apply interval between 1m and 24h; default 5m.'},
 'suspend':{'type':'boolean','description':'Stop applying new revisions without removing anything.'}}}
gitops_rules=[
 {'rule':"!has(self.gitops) || has(self.vcs)",'message':'GitOps requires spec.vcs'},
 {'rule':"!has(self.gitops) || !has(self.vcs) || self.vcs.provider == 'gitlab' || (self.vcs.provider == 'github' && !self.gitops.repository.contains('/'))",'message':'GitOps repository must be a path in the GitLab group or a single GitHub repository name; Gitea is not supported'}]
tiers=props['tiers']
# Existing schema uses named tier properties.
argocd={'type':'object','required':['enabled'],'properties':{'enabled':{'type':'boolean'},'version':{'type':'string','enum':['9.7.1']}}}
for tier in ('nonprod','prod'):
 tiers['properties'][tier]['properties']['argocd']=argocd
 if tier=='prod':
  tiers['properties'][tier]['x-kubernetes-validations']=[v for v in tiers['properties'][tier].get('x-kubernetes-validations',[]) if 'Argo CD' not in v.get('message','')]
  rule={'rule':"!has(self.argocd)",'message':'Argo CD is supported only in nonprod; use OpenChoreo promotion for prod'}
  if rule not in tiers['properties'][tier]['x-kubernetes-validations']:tiers['properties'][tier]['x-kubernetes-validations'].append(rule)
# Removing VCS deactivates Argo and triggers credential cleanup.
s['spec']['x-kubernetes-validations']=[v for v in s['spec'].get('x-kubernetes-validations',[]) if v.get('message') != 'Argo CD requires spec.vcs']
s['spec']['x-kubernetes-validations']=[v for v in s['spec']['x-kubernetes-validations'] if v not in gitops_rules and not v.get('message','').startswith('GitOps')]+gitops_rules
s['status']['properties']['argocdURL']={'type':'string'}
def lists(v):
 if isinstance(v,dict):
  v.pop('uniqueItems',None)
  if v.get('type')=='array':v.setdefault('x-kubernetes-list-type','atomic')
  for x in v.values():lists(x)
 elif isinstance(v,list):
  for x in v:lists(x)
lists(d)
text=json.dumps(d,indent=2)+'\n'
p.write_text(text)
Path('charts/aep-operator/crds/aep.aenix.io_organizations.yaml').write_text(text)
