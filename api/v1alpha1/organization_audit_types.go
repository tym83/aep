package v1alpha1

// AuditSpec routes the organization's audit stream to its SIEM and archive
// destinations (docs/audit.md). The shared audit forwarder delivers it; the
// operator writes the forwarder configuration and reports the conditions
// AuditSourcesReady, AuditDestinationsReady and AuditDeliveryHealthy.
// +kubebuilder:validation:XValidation:rule="self.destinations.all(d, self.destinations.exists_one(e, e.name == d.name))",message="destination names must be unique"
type AuditSpec struct {
	// Suspend stops delivery to every destination. Events keep entering the
	// organization's queue up to its bound; the oldest are then dropped and
	// counted, and the platform archive keeps them.
	Suspend bool `json:"suspend,omitempty"`
	// Sources selects the source categories of the organization's stream:
	// management (Organization and ChangeRequest observations), kubernetes
	// (API server audit), openchoreo (OpenChoreo API audit) and cozyai.
	// Default management.
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:Enum=management;kubernetes;openchoreo;cozyai
	// +listType=set
	Sources []string `json:"sources,omitempty"`
	// Destinations receive every event of the stream, each with its own
	// durable cursor.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Destinations []AuditDestination `json:"destinations"`
}

// AuditDestination is one SIEM or archive endpoint. Secrets live in the
// audit forwarder namespace and carry the label
// aep.aenix.io/audit-organization=<organization>; the platform repository
// provides them and the operator never writes them.
// +kubebuilder:validation:XValidation:rule="!has(self.format) || self.type == 'syslog'",message="format applies to syslog only"
// +kubebuilder:validation:XValidation:rule="self.type == 'syslog' ? self.endpoint.matches('^[^/:]+:[0-9]+$') : self.endpoint.startsWith('https://')",message="syslog endpoint is host:port, other endpoints are https URLs"
// +kubebuilder:validation:XValidation:rule="self.type != 's3' || has(self.s3)",message="s3 destinations require s3.bucket"
// +kubebuilder:validation:XValidation:rule="!(self.type in ['splunk-hec', 'elastic', 's3']) || has(self.credentialsSecretRef)",message="splunk-hec, elastic and s3 destinations require credentialsSecretRef"
type AuditDestination struct {
	// Name identifies the destination in status and metrics.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=splunk-hec;elastic;syslog;opensearch;s3
	Type string `json:"type"`
	// Endpoint is the HTTPS base URL (Splunk HEC, Elasticsearch, OpenSearch,
	// S3) or the TLS syslog host:port.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Endpoint string `json:"endpoint"`
	// Format of syslog messages: json (the sealed event) or cef (ArcSight
	// CEF, for Microsoft Sentinel through the Azure Monitor Agent).
	// +kubebuilder:validation:Enum=json;cef
	Format string `json:"format,omitempty"`
	// CredentialsSecretRef names the credentials: token (splunk-hec); apiKey,
	// or username and password (elastic); username and password
	// (opensearch, optional); accessKeyID and secretAccessKey (s3); tls.crt
	// and tls.key, a client certificate (syslog, optional).
	CredentialsSecretRef *SecretNameReference `json:"credentialsSecretRef,omitempty"`
	// CABundleSecretRef names a Secret with ca.crt trusted in addition to the
	// system roots.
	CABundleSecretRef *SecretNameReference `json:"caBundleSecretRef,omitempty"`
	Splunk            *AuditSplunk         `json:"splunk,omitempty"`
	Elastic           *AuditElastic        `json:"elastic,omitempty"`
	OpenSearch        *AuditOpenSearch     `json:"opensearch,omitempty"`
	S3                *AuditS3             `json:"s3,omitempty"`
}

type AuditSplunk struct {
	// +kubebuilder:validation:MaxLength=80
	Index string `json:"index,omitempty"`
	// Source defaults to aep:<stream>.
	// +kubebuilder:validation:MaxLength=200
	Source string `json:"source,omitempty"`
	// Sourcetype defaults to aep:audit, the sourcetype of the AEP Splunk package.
	// +kubebuilder:validation:MaxLength=200
	Sourcetype string `json:"sourcetype,omitempty"`
	// Ack waits for indexer acknowledgement before a batch counts as
	// delivered; the HEC token must have acknowledgement enabled.
	Ack bool `json:"ack,omitempty"`
}

type AuditElastic struct {
	// DataStream defaults to logs-aep.audit-<organization>.
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]*$`
	DataStream string `json:"dataStream,omitempty"`
	// Pipeline is an ingest pipeline applied to every document, such as the
	// aep-audit-ecs pipeline of the AEP Elastic package.
	// +kubebuilder:validation:MaxLength=200
	Pipeline string `json:"pipeline,omitempty"`
}

type AuditOpenSearch struct {
	// Index defaults to aep-audit-<organization>.
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]*$`
	Index string `json:"index,omitempty"`
}

type AuditS3 struct {
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	Bucket string `json:"bucket"`
	// Prefix defaults to aep-audit/<organization>.
	// +kubebuilder:validation:MaxLength=512
	Prefix string `json:"prefix,omitempty"`
	// +kubebuilder:validation:MaxLength=64
	Region string `json:"region,omitempty"`
}
