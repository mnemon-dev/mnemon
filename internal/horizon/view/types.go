package view

import (
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	CurrentDeliveryPolicyVersion = "search-delivery/2"
	PresetHorizonV1              = "horizon/v1"
)

type Need struct {
	Text        string `json:"text"`
	All         bool   `json:"all"`
	Covered     bool   `json:"covered"`
	HasEvidence bool   `json:"hasEvidence"`
	Evaluated   bool   `json:"evaluated"`
}

type ReadStats struct {
	Searches      int            `json:"searches"`
	PlannerCalls  int            `json:"plannerCalls"`
	DecisionCalls int            `json:"decisionCalls"`
	QueryMS       float64        `json:"queryMs"`
	ModelMS       float64        `json:"modelMs"`
	LexicalMS     float64        `json:"lexicalMs,omitempty"`
	Candidates    int            `json:"candidates"`
	Usage         safety.Usage   `json:"usage"`
	Degraded      []string       `json:"degraded,omitempty"`
	IndexRoutes   map[string]int `json:"indexRoutes,omitempty"`
}

type ViewEntry struct {
	Handle   string   `json:"handle"`
	Kind     string   `json:"kind"`
	Title    string   `json:"title"`
	Count    int      `json:"count"`
	Date     string   `json:"date,omitempty"`
	Sources  []string `json:"sources,omitempty"`
	Conflict bool     `json:"conflict,omitempty"`
}

type CitationSummary struct {
	ID             string `json:"id"`
	Hash           string `json:"hash"`
	OriginRecordID string `json:"originRecordId,omitempty"`
	SourceID       string `json:"sourceId,omitempty"`
	RecordID       string `json:"recordId,omitempty"`
	Role           string `json:"role,omitempty"`
	Heading        string `json:"heading,omitempty"`
	Anchor         string `json:"anchor,omitempty"`
	Title          string `json:"title,omitempty"`
	Locator        string `json:"locator,omitempty"`
	Start          int    `json:"start"`
	End            int    `json:"end"`
}

type ReadViewRequest struct {
	ID                    string               `json:"id"`
	Scope                 store.Scope          `json:"scope,omitempty"`
	Node                  string               `json:"node,omitempty"`
	Version               string               `json:"version,omitempty"`
	Generation            int64                `json:"generation,omitempty"`
	Cursor                string               `json:"cursor,omitempty"`
	Offset                int                  `json:"offset,omitempty"`
	IfVersion             string               `json:"ifVersion,omitempty"`
	SourceDetail          string               `json:"sourceDetail,omitempty"`
	ConsumerID            string               `json:"consumerId,omitempty"`
	WindowID              string               `json:"windowId,omitempty"`
	SearchPolicy          string               `json:"-"`
	RequiredPolicyVersion string               `json:"-"`
	CurrentMask           *bool                `json:"-"`
	CurrentBuildSignature func(ViewSpec) string `json:"-"`
	UseByteCursor         bool `json:"-"`
	IncludeDeliveryDigest bool `json:"-"`
}

// MandatoryDelta carries an active source-attached requirement, supersession, or revocation notice.
type MandatoryDelta struct {
	DeltaID        string `json:"deltaId"`
	RecordID       string `json:"recordId,omitempty"`
	OriginSourceID string `json:"originSourceId,omitempty"`
	SupersedesID   string `json:"supersedesId,omitempty"`
	IsRevocation   bool   `json:"isRevocation,omitempty"`
	Title          string `json:"title,omitempty"`
	Content        string `json:"content"`
}

type ViewReadStats struct {
	ModelCalls int `json:"modelCalls"`
}

type ViewEvidence struct {
	store.Evidence
	Handle string `json:"handle"`
}

type ViewPage struct {
	Spec              ViewSpec                     `json:"spec"`
	ID                string                       `json:"id"`
	Version           string                       `json:"version"`
	Revision          string                       `json:"revision"`
	RawRevision       string                       `json:"rawRevision"`
	IndexRevision     string                       `json:"indexRevision"`
	IndexStale        bool                         `json:"indexStale,omitempty"`
	NoEvidence        bool                         `json:"noEvidence"`
	ConfigOutdated    bool                         `json:"configOutdated,omitempty"`
	Pending           int                          `json:"pending"`
	Changed           bool                         `json:"changed"`
	NotModified       bool                         `json:"notModified,omitempty"`
	RecordsLimited    bool                         `json:"recordsLimited,omitempty"`
	Text              string                       `json:"text"`
	Items             []ViewEntry                  `json:"items"`
	Evidence          []ViewEvidence               `json:"evidence,omitempty"`
	Next              *int                         `json:"next,omitempty"`
	NextCursor        string                       `json:"nextCursor,omitempty"`
	Total             int                          `json:"total"`
	Truncated         bool                         `json:"truncated,omitempty"`
	Expanded          []string                     `json:"expanded"`
	Resume            ViewPosition                 `json:"resume"`
	Invalidated       []string                     `json:"invalidated"`
	Stats             ViewReadStats                `json:"stats"`
	SearchItems         []ViewSearchItem             `json:"searchItems,omitempty"`
	CitationSummaries   map[string][]CitationSummary `json:"citationSummaries,omitempty"`
	Sources           map[string][]store.Reference `json:"sources,omitempty"`
	Generation        int64                        `json:"generation,omitempty"`
	SpecVersion       int64                        `json:"specVersion,omitempty"`
	NeedsRefresh        bool                    `json:"needsRefresh,omitempty"`
	LatestOperation     *store.OperationSummary `json:"latestOperation,omitempty"`
	SearchStats         *ReadStats              `json:"searchStats,omitempty"`
	DeliveryID          string                     `json:"deliveryId,omitempty"`
	PayloadDigest       string                     `json:"payloadDigest,omitempty"`
	MandatoryDeltas     []MandatoryDelta           `json:"mandatoryDeltas,omitempty"`
	CoveredDeltaIDs     []string                   `json:"coveredDeltaIds,omitempty"`
	UndeliveredDeltaIDs []string                   `json:"undeliveredDeltaIds,omitempty"`
	VersionGap          bool                       `json:"versionGap,omitempty"`
}
