package policyv2

import "time"

const (
	ListModeShared    = "shared"
	ListModeDedicated = "dedicated"

	KindDomain = "domain"
	KindIP     = "ip"

	FamilyIPv4 AddressFamily = "ipv4"
	FamilyIPv6 AddressFamily = "ipv6"
)

type AddressFamily string

type EgressFamily struct {
	Family       AddressFamily `json:"family"`
	Enabled      bool          `json:"enabled"`
	WANInterface string        `json:"wanInterface"`
	Gateway      string        `json:"gateway"`
	RouteTable   string        `json:"routeTable"`
	RouteMode    string        `json:"routeMode"`
	NATMode      string        `json:"natMode"`
	WANSource    string        `json:"wanSource"`
}

type Egress struct {
	ID              string         `json:"id"`
	Origin          EgressOrigin   `json:"origin,omitempty"`
	Name            string         `json:"name"`
	Priority        int            `json:"priority"`
	ListMode        string         `json:"listMode"`
	ListName        string         `json:"listName"`
	DNSUpstream     string         `json:"dnsUpstream"`
	FakeAlias       string         `json:"fakeAlias"`
	FailureMode     string         `json:"failureMode"`
	RouterOutput    bool           `json:"routerOutput"`
	Enabled         bool           `json:"enabled"`
	Revision        int64          `json:"revision"`
	PendingDeletion bool           `json:"pendingDeletion"`
	Applied         bool           `json:"applied"`
	Families        []EgressFamily `json:"families"`
	CreatedAt       time.Time      `json:"-"`
	UpdatedAt       time.Time      `json:"-"`
}

type Source struct {
	ID                string          `json:"id"`
	EgressID          string          `json:"egressId"`
	Type              string          `json:"type"`
	Kind              string          `json:"kind"`
	PresetID          string          `json:"presetId,omitempty"`
	Name              string          `json:"name"`
	URL               string          `json:"url,omitempty"`
	Schedule          string          `json:"schedule"`
	Enabled           bool            `json:"enabled"`
	ActiveVersionID   string          `json:"activeVersionId"`
	PendingVersionID  string          `json:"-"`
	LastGoodVersionID string          `json:"lastGoodVersionId"`
	ETag              string          `json:"etag,omitempty"`
	LastModified      string          `json:"lastModified,omitempty"`
	NextRunAt         time.Time       `json:"nextRunAt,omitempty"`
	Revision          int64           `json:"revision"`
	PendingDeletion   bool            `json:"pendingDeletion"`
	Applied           bool            `json:"-"`
	Versions          []SourceVersion `json:"versions"`
	Counts            map[string]int  `json:"counts"`
	CreatedAt         time.Time       `json:"-"`
	UpdatedAt         time.Time       `json:"-"`
}

type SourceVersion struct {
	ID             string         `json:"id"`
	SourceID       string         `json:"sourceId"`
	SHA256         string         `json:"sha256"`
	CompressedYAML []byte         `json:"-"`
	State          string         `json:"state"`
	Error          string         `json:"error,omitempty"`
	HTTPStatus     int            `json:"httpStatus,omitempty"`
	Counts         map[string]int `json:"counts"`
	Diff           map[string]any `json:"diff"`
	CreatedAt      time.Time      `json:"createdAt"`
}

type SourceRule struct {
	VersionID string `json:"-"`
	RuleType  string `json:"type"`
	Domain    string `json:"domain"`
}

type SourceRefresh struct {
	NotModified  bool
	ETag         string
	LastModified string
	Version      *SourceVersion
	Rules        []SourceRule
}

type DeviceState struct {
	DeviceID        string
	TrafficIngress  []byte
	DesiredRevision int64
	AppliedRevision int64
	// AutoRevision is the last desired revision produced by a source refresh
	// on top of an applied state. Any user edit moves DesiredRevision past it.
	AutoRevision int64
	AppliedHash  string
	AppliedAt    time.Time
	Job          ApplyJob
}

type ApplyJob struct {
	Warnings   []PlanIssue `json:"warnings,omitempty"`
	ID         string      `json:"id"`
	PlanID     string      `json:"planId"`
	State      string      `json:"state"`
	Phase      string      `json:"phase"`
	Progress   int         `json:"progress"`
	Error      string      `json:"error,omitempty"`
	CreatedAt  time.Time   `json:"createdAt"`
	StartedAt  time.Time   `json:"startedAt,omitempty"`
	FinishedAt time.Time   `json:"finishedAt,omitempty"`
}

func (j ApplyJob) Terminal() bool {
	switch j.State {
	case "committed", "failed":
		return true
	default:
		return false
	}
}

func (s DeviceState) Applied() bool {
	return s.DesiredRevision == s.AppliedRevision
}

// AutoApplicable reports whether the background scheduler may apply the
// desired state: either it is already applied, or only source refreshes have
// changed it since. User edits always wait for an explicit apply.
func (s DeviceState) AutoApplicable() bool {
	return s.Applied() || s.DesiredRevision == s.AutoRevision
}

// NormalizeSourceKind maps a requested source content kind to the stored
// value; empty and unknown legacy values read as domain.
func NormalizeSourceKind(kind string) string {
	if kind == KindIP {
		return KindIP
	}
	return KindDomain
}
