"""Add spec.audit (per-organization SIEM delivery, docs/audit.md) to the
hand-maintained Organization schema and chart copy.

The schema mirrors api/v1alpha1/organization_audit_types.go, as controller-gen
renders it with every array marked atomic."""
import json
from pathlib import Path
p=Path('config/crd/aep.aenix.io_organizations.yaml')
d=json.loads(p.read_text())
props=d['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']['spec']['properties']
props['audit']=json.loads(r'''
{
 "description": "Audit, when set, delivers the organization's audit stream to its SIEM.",
 "properties": {
  "destinations": {
   "description": "Destinations receive every event of the stream, each with its own\ndurable cursor.",
   "items": {
    "description": "AuditDestination is one SIEM or archive endpoint. Secrets live in the\naudit forwarder namespace and carry the label\naep.aenix.io/audit-organization=<organization>; the platform repository\nprovides them and the operator never writes them.",
    "properties": {
     "caBundleSecretRef": {
      "description": "CABundleSecretRef names a Secret with ca.crt trusted in addition to the\nsystem roots.",
      "properties": {
       "name": {
        "type": "string"
       }
      },
      "required": [
       "name"
      ],
      "type": "object"
     },
     "credentialsSecretRef": {
      "description": "CredentialsSecretRef names the credentials: token (splunk-hec); apiKey,\nor username and password (elastic); username and password\n(opensearch, optional); accessKeyID and secretAccessKey (s3); tls.crt\nand tls.key, a client certificate (syslog, optional).",
      "properties": {
       "name": {
        "type": "string"
       }
      },
      "required": [
       "name"
      ],
      "type": "object"
     },
     "elastic": {
      "properties": {
       "dataStream": {
        "description": "DataStream defaults to logs-aep.audit-<organization>.",
        "maxLength": 200,
        "pattern": "^[a-z0-9][a-z0-9._-]*$",
        "type": "string"
       },
       "pipeline": {
        "description": "Pipeline is an ingest pipeline applied to every document, such as the\naep-audit-ecs pipeline of the AEP Elastic package.",
        "maxLength": 200,
        "type": "string"
       }
      },
      "type": "object"
     },
     "endpoint": {
      "description": "Endpoint is the HTTPS base URL (Splunk HEC, Elasticsearch, OpenSearch,\nS3) or the TLS syslog host:port.",
      "maxLength": 2048,
      "minLength": 1,
      "type": "string"
     },
     "format": {
      "description": "Format of syslog messages: json (the sealed event) or cef (ArcSight\nCEF, for Microsoft Sentinel through the Azure Monitor Agent).",
      "enum": [
       "json",
       "cef"
      ],
      "type": "string"
     },
     "name": {
      "description": "Name identifies the destination in status and metrics.",
      "maxLength": 40,
      "minLength": 1,
      "pattern": "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$",
      "type": "string"
     },
     "opensearch": {
      "properties": {
       "index": {
        "description": "Index defaults to aep-audit-<organization>.",
        "maxLength": 200,
        "pattern": "^[a-z0-9][a-z0-9._-]*$",
        "type": "string"
       }
      },
      "type": "object"
     },
     "s3": {
      "properties": {
       "bucket": {
        "maxLength": 63,
        "minLength": 3,
        "type": "string"
       },
       "prefix": {
        "description": "Prefix defaults to aep-audit/<organization>.",
        "maxLength": 512,
        "type": "string"
       },
       "region": {
        "maxLength": 64,
        "type": "string"
       }
      },
      "required": [
       "bucket"
      ],
      "type": "object"
     },
     "splunk": {
      "properties": {
       "ack": {
        "description": "Ack waits for indexer acknowledgement before a batch counts as\ndelivered; the HEC token must have acknowledgement enabled.",
        "type": "boolean"
       },
       "index": {
        "maxLength": 80,
        "type": "string"
       },
       "source": {
        "description": "Source defaults to aep:<stream>.",
        "maxLength": 200,
        "type": "string"
       },
       "sourcetype": {
        "description": "Sourcetype defaults to aep:audit, the sourcetype of the AEP Splunk package.",
        "maxLength": 200,
        "type": "string"
       }
      },
      "type": "object"
     },
     "type": {
      "enum": [
       "splunk-hec",
       "elastic",
       "syslog",
       "opensearch",
       "s3"
      ],
      "type": "string"
     }
    },
    "required": [
     "endpoint",
     "name",
     "type"
    ],
    "type": "object",
    "x-kubernetes-validations": [
     {
      "message": "format applies to syslog only",
      "rule": "!has(self.format) || self.type == 'syslog'"
     },
     {
      "message": "syslog endpoint is host:port, other endpoints are https URLs",
      "rule": "self.type == 'syslog' ? self.endpoint.matches('^[^/:]+:[0-9]+$') : self.endpoint.startsWith('https://')"
     },
     {
      "message": "s3 destinations require s3.bucket",
      "rule": "self.type != 's3' || has(self.s3)"
     },
     {
      "message": "splunk-hec, elastic and s3 destinations require credentialsSecretRef",
      "rule": "!(self.type in ['splunk-hec', 'elastic', 's3']) || has(self.credentialsSecretRef)"
     }
    ]
   },
   "maxItems": 8,
   "minItems": 1,
   "type": "array",
   "x-kubernetes-list-type": "atomic"
  },
  "sources": {
   "description": "Sources selects the source categories of the organization's stream:\nmanagement (Organization and ChangeRequest observations), kubernetes\n(API server audit), openchoreo (OpenChoreo API audit) and cozyai.\nDefault management.",
   "items": {
    "enum": [
     "management",
     "kubernetes",
     "openchoreo",
     "cozyai"
    ],
    "type": "string"
   },
   "maxItems": 4,
   "type": "array",
   "x-kubernetes-list-type": "set"
  },
  "suspend": {
   "description": "Suspend stops delivery to every destination. Events keep entering the\norganization's queue up to its bound; the oldest are then dropped and\ncounted, and the platform archive keeps them.",
   "type": "boolean"
  }
 },
 "required": [
  "destinations"
 ],
 "type": "object",
 "x-kubernetes-validations": [
  {
   "message": "destination names must be unique",
   "rule": "self.destinations.all(d, self.destinations.exists_one(e, e.name == d.name))"
  }
 ]
}
''')
text=json.dumps(d,indent=2)+'\n'
p.write_text(text)
Path('charts/aep-operator/crds/aep.aenix.io_organizations.yaml').write_text(text)
