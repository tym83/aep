package audit

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// The operator and the forwarder exchange per-organization audit
// configuration and delivery status through ConfigMaps in the forwarder
// namespace. The operator writes OrgConfig (never credentials, only Secret
// names); the forwarder writes OrgStatus and SourcesStatus.
const (
	// OrganizationLabel marks a configuration ConfigMap, a status ConfigMap
	// and every destination Secret with the organization it belongs to. The
	// forwarder refuses a destination Secret without the matching label, so
	// one organization cannot name another's credentials.
	OrganizationLabel = "aep.aenix.io/audit-organization"
	// StatusLabel marks the status ConfigMaps the forwarder owns.
	StatusLabel = "aep.aenix.io/audit-status"
	// SourceLabel marks a Secret registering one source credential with the
	// forwarder. Its value is the source category.
	SourceLabel = "aep.aenix.io/audit-source"
	ConfigKey   = "config.json"
	StatusKey   = "status.json"
	// SourcesStatusName is the ConfigMap with the heartbeat of every source.
	SourcesStatusName = "aep-audit-status"
)

// Source categories select what an organization's stream contains.
const (
	CategoryManagement = "management"
	CategoryKubernetes = "kubernetes"
	CategoryOpenChoreo = "openchoreo"
	CategoryCozyAI     = "cozyai"
)

// Categories are every source category, in display order.
var Categories = []string{CategoryManagement, CategoryKubernetes, CategoryOpenChoreo, CategoryCozyAI}

// Destination types.
const (
	TypeSplunkHEC  = "splunk-hec"
	TypeElastic    = "elastic"
	TypeSyslog     = "syslog"
	TypeOpenSearch = "opensearch"
	TypeS3         = "s3"
)

// DestinationTypes are every destination type.
var DestinationTypes = []string{TypeSplunkHEC, TypeElastic, TypeSyslog, TypeOpenSearch, TypeS3}

// ManagementWatchSource is the source of the forwarder's own watch of
// Organizations and ChangeRequests.
const ManagementWatchSource = "management-watch"

// OrgConfigName is the configuration ConfigMap of org.
func OrgConfigName(org string) string { return "aep-audit-org-" + org }

// OrgStatusName is the status ConfigMap of org.
func OrgStatusName(org string) string { return "aep-audit-status-" + org }

// OrgConfig is the audit configuration of one organization.
type OrgConfig struct {
	Organization string `json:"organization"`
	UID          string `json:"uid"`
	// Generation is the Organization generation this configuration renders.
	Generation   int64               `json:"generation"`
	Suspend      bool                `json:"suspend,omitempty"`
	Sources      []string            `json:"sources"`
	Destinations []DestinationConfig `json:"destinations"`
}

// DestinationConfig is one SIEM or archive destination. Secret names refer to
// Secrets in the forwarder namespace labelled with the organization.
type DestinationConfig struct {
	Name              string             `json:"name"`
	Type              string             `json:"type"`
	Endpoint          string             `json:"endpoint"`
	Format            string             `json:"format,omitempty"`
	CredentialsSecret string             `json:"credentialsSecret,omitempty"`
	CABundleSecret    string             `json:"caBundleSecret,omitempty"`
	Splunk            *SplunkOptions     `json:"splunk,omitempty"`
	Elastic           *ElasticOptions    `json:"elastic,omitempty"`
	OpenSearch        *OpenSearchOptions `json:"opensearch,omitempty"`
	S3                *S3Options         `json:"s3,omitempty"`
}

type SplunkOptions struct {
	Index      string `json:"index,omitempty"`
	Source     string `json:"source,omitempty"`
	Sourcetype string `json:"sourcetype,omitempty"`
	// Ack polls indexer acknowledgement before a batch counts as delivered.
	Ack bool `json:"ack,omitempty"`
}
type ElasticOptions struct {
	DataStream string `json:"dataStream,omitempty"`
	Pipeline   string `json:"pipeline,omitempty"`
}
type OpenSearchOptions struct {
	Index string `json:"index,omitempty"`
}
type S3Options struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix,omitempty"`
	Region string `json:"region,omitempty"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
var indexRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// Validate checks a configuration the forwarder is about to apply. The
// operator runs the same check before writing it.
func (c OrgConfig) Validate() error {
	if !nameRE.MatchString(c.Organization) || c.UID == "" {
		return fmt.Errorf("organization name and UID are required")
	}
	for _, s := range c.Sources {
		if !slices.Contains(Categories, s) {
			return fmt.Errorf("unknown source category %q", s)
		}
	}
	if len(c.Destinations) == 0 {
		return fmt.Errorf("at least one destination is required")
	}
	seen := map[string]bool{}
	for _, d := range c.Destinations {
		if err := d.Validate(); err != nil {
			return fmt.Errorf("destination %s: %w", d.Name, err)
		}
		if seen[d.Name] {
			return fmt.Errorf("destination %s is listed twice", d.Name)
		}
		seen[d.Name] = true
	}
	return nil
}

// Validate checks one destination.
func (d DestinationConfig) Validate() error {
	if !nameRE.MatchString(d.Name) || len(d.Name) > 40 {
		return fmt.Errorf("name must be a DNS label of at most 40 characters")
	}
	if !slices.Contains(DestinationTypes, d.Type) {
		return fmt.Errorf("type must be one of %s", strings.Join(DestinationTypes, ", "))
	}
	if d.Format != "" && (d.Type != TypeSyslog || (d.Format != "json" && d.Format != "cef")) {
		return fmt.Errorf("format is json or cef and applies to syslog only")
	}
	for _, secret := range []string{d.CredentialsSecret, d.CABundleSecret} {
		if secret != "" && (len(secret) > 253 || !regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`).MatchString(secret)) {
			return fmt.Errorf("secret %q is not a valid name", secret)
		}
	}
	switch d.Type {
	case TypeSyslog:
		host, port, err := net.SplitHostPort(d.Endpoint)
		if err != nil || host == "" || port == "" {
			return fmt.Errorf("syslog endpoint must be host:port")
		}
	default:
		u, err := url.Parse(d.Endpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("endpoint must be an https URL without credentials, query or fragment")
		}
	}
	switch d.Type {
	case TypeSplunkHEC:
		if d.CredentialsSecret == "" {
			return fmt.Errorf("splunk-hec requires credentialsSecret with key token")
		}
	case TypeElastic:
		if d.CredentialsSecret == "" {
			return fmt.Errorf("elastic requires credentialsSecret with apiKey or username and password")
		}
		if d.Elastic != nil && d.Elastic.DataStream != "" && !indexRE.MatchString(d.Elastic.DataStream) {
			return fmt.Errorf("elastic.dataStream is not a valid data stream name")
		}
	case TypeOpenSearch:
		if d.OpenSearch != nil && d.OpenSearch.Index != "" && !indexRE.MatchString(d.OpenSearch.Index) {
			return fmt.Errorf("opensearch.index is not a valid index name")
		}
	case TypeS3:
		if d.S3 == nil || d.S3.Bucket == "" {
			return fmt.Errorf("s3 requires s3.bucket")
		}
		if d.CredentialsSecret == "" {
			return fmt.Errorf("s3 requires credentialsSecret with accessKeyID and secretAccessKey")
		}
	}
	return nil
}

// RequiredKeys returns the credential Secret keys a destination needs: every
// key of one of the returned alternatives must be present.
func (d DestinationConfig) RequiredKeys() [][]string {
	switch d.Type {
	case TypeSplunkHEC:
		return [][]string{{"token"}}
	case TypeElastic:
		return [][]string{{"apiKey"}, {"username", "password"}}
	case TypeOpenSearch:
		return [][]string{{"username", "password"}}
	case TypeS3:
		return [][]string{{"accessKeyID", "secretAccessKey"}}
	case TypeSyslog:
		return [][]string{{"tls.crt", "tls.key"}}
	}
	return nil
}

// MissingKeys reports which keys of data the destination needs but lacks, or
// nil when one alternative is complete.
func (d DestinationConfig) MissingKeys(data map[string][]byte) []string {
	alternatives := d.RequiredKeys()
	if len(alternatives) == 0 {
		return nil
	}
	var first []string
	for i, keys := range alternatives {
		var missing []string
		for _, k := range keys {
			if len(data[k]) == 0 {
				missing = append(missing, k)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if i == 0 {
			first = missing
		}
	}
	return first
}

// OrgStatus is what the forwarder reports about one organization.
type OrgStatus struct {
	Organization string `json:"organization"`
	UID          string `json:"uid"`
	// ConfigGeneration is the Organization generation of the configuration
	// the forwarder applies; ConfigError is set when it refused it.
	ConfigGeneration int64               `json:"configGeneration"`
	ConfigError      string              `json:"configError,omitempty"`
	UpdatedAt        string              `json:"updatedAt"`
	Suspended        bool                `json:"suspended,omitempty"`
	Sources          []SourceStatus      `json:"sources"`
	LastEventAt      string              `json:"lastEventAt,omitempty"`
	Queue            QueueStatus         `json:"queue"`
	Destinations     []DestinationStatus `json:"destinations"`
}

// QueueStatus is the durable per-organization queue.
type QueueStatus struct {
	Events        int    `json:"events"`
	Bytes         int    `json:"bytes"`
	CapacityBytes int    `json:"capacityBytes"`
	LastSequence  uint64 `json:"lastSequence"`
}

// SourceStatus is one source feeding a stream. LastSeen is the last
// authenticated contact or watch heartbeat, LastEvent the last accepted event.
type SourceStatus struct {
	Name         string `json:"name"`
	Category     string `json:"category"`
	Organization string `json:"organization,omitempty"`
	LastSeen     string `json:"lastSeen,omitempty"`
	LastEvent    string `json:"lastEvent,omitempty"`
}

// DestinationStatus is the delivery state of one destination.
type DestinationStatus struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Format string `json:"format,omitempty"`
	// Ready is false while the destination cannot be built (missing Secret,
	// bad CA bundle); LastError then has class "config".
	Ready               bool         `json:"ready"`
	LastAttemptAt       string       `json:"lastAttemptAt,omitempty"`
	LastAckAt           string       `json:"lastAckAt,omitempty"`
	LastAckSequence     uint64       `json:"lastAckSequence,omitempty"`
	LastAckEventID      string       `json:"lastAckEventId,omitempty"`
	Backlog             int          `json:"backlog"`
	OldestPendingAt     string       `json:"oldestPendingAt,omitempty"`
	Delivered           uint64       `json:"delivered"`
	Dropped             uint64       `json:"dropped"`
	LastDropAt          string       `json:"lastDropAt,omitempty"`
	ConsecutiveFailures int          `json:"consecutiveFailures"`
	LastError           *ErrorStatus `json:"lastError,omitempty"`
}

// ErrorStatus classifies the last failure without its message, which can
// carry receiver output.
type ErrorStatus struct {
	Class      string `json:"class"`
	HTTPStatus int    `json:"httpStatus,omitempty"`
	At         string `json:"at"`
}

// SourcesStatus lists every source the forwarder knows.
type SourcesStatus struct {
	UpdatedAt string         `json:"updatedAt"`
	Sources   []SourceStatus `json:"sources"`
}
