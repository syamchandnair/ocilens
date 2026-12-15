// Package registry defines the provider abstraction used by OCILens and
// ships two implementations: a generic OCI/Docker-V2 provider and an Azure
// Container Registry (ACR) provider that layers the ACR-specific REST API
// (/acr/v1) on top for timestamps, locks and untagged-manifest views.
package registry

import (
	"context"
	"errors"
	"time"
)

// ErrUnsupported is returned when a provider does not implement an operation.
var ErrUnsupported = errors.New("operation not supported by this registry type")

// Capabilities advertise optional features so the UI can adapt.
type Capabilities struct {
	TagTimestamps   bool `json:"tagTimestamps"`   // createdAt/updatedAt per tag without extra calls
	Lock            bool `json:"lock"`            // changeable attributes (deleteEnabled/writeEnabled)
	ManifestListing bool `json:"manifestListing"` // list manifests incl. untagged
	DeleteTagOnly   bool `json:"deleteTagOnly"`   // delete a tag without deleting the manifest
	DeleteRepo      bool `json:"deleteRepo"`
	RepoStats       bool `json:"repoStats"` // cheap per-repository tag/manifest counts and timestamps
}

// RepoStats are per-repository counters from a single upstream call.
type RepoStats struct {
	Name          string     `json:"name"`
	TagCount      int        `json:"tagCount"`
	ManifestCount int        `json:"manifestCount"`
	CreatedAt     *time.Time `json:"createdAt,omitempty"`
	UpdatedAt     *time.Time `json:"updatedAt,omitempty"`
}

// Info describes a configured registry.
type Info struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	Type         string       `json:"type"`
	Host         string       `json:"host"`
	Capabilities Capabilities `json:"capabilities"`
}

// Attributes are ACR "changeable attributes". nil means "unknown / default".
type Attributes struct {
	DeleteEnabled *bool `json:"deleteEnabled,omitempty"`
	WriteEnabled  *bool `json:"writeEnabled,omitempty"`
	ReadEnabled   *bool `json:"readEnabled,omitempty"`
	ListEnabled   *bool `json:"listEnabled,omitempty"`
}

// Locked reports whether deletes are blocked.
func (a *Attributes) Locked() bool {
	return a != nil && ((a.DeleteEnabled != nil && !*a.DeleteEnabled) || (a.WriteEnabled != nil && !*a.WriteEnabled))
}

// Tag is one tag in a repository.
type Tag struct {
	Name      string      `json:"name"`
	Digest    string      `json:"digest"`
	CreatedAt *time.Time  `json:"createdAt,omitempty"`
	UpdatedAt *time.Time  `json:"updatedAt,omitempty"`
	Signed    bool        `json:"signed,omitempty"`
	Attrs     *Attributes `json:"attributes,omitempty"`
	Locked    bool        `json:"locked"`
	// Enriched from the manifest listing when the registry offers one (ACR).
	Size         int64  `json:"size,omitempty"`         // compressed image size, bytes
	Architecture string `json:"architecture,omitempty"` // "" for multi-arch
	OS           string `json:"os,omitempty"`
	MultiArch    bool   `json:"multiArch,omitempty"`
	// Manifest media type, when the listing learnt it (generic OCI HEADs).
	MediaType string `json:"mediaType,omitempty"`
}

// ManifestInfo is one manifest (tagged or not) in a repository.
type ManifestInfo struct {
	Digest       string      `json:"digest"`
	MediaType    string      `json:"mediaType,omitempty"`
	Size         int64       `json:"size,omitempty"`
	Architecture string      `json:"architecture,omitempty"`
	OS           string      `json:"os,omitempty"`
	CreatedAt    *time.Time  `json:"createdAt,omitempty"`
	UpdatedAt    *time.Time  `json:"updatedAt,omitempty"`
	Tags         []string    `json:"tags"`
	Attrs        *Attributes `json:"attributes,omitempty"`
	Locked       bool        `json:"locked"`
}

// Descriptor is an OCI content descriptor.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Variant      string `json:"variant,omitempty"`
	} `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ManifestDetail is the expanded view of a manifest.
type ManifestDetail struct {
	Digest       string            `json:"digest"`
	MediaType    string            `json:"mediaType"`
	ArtifactType string            `json:"artifactType,omitempty"`
	TotalSize    int64             `json:"totalSize"`
	Config       *Descriptor       `json:"config,omitempty"`
	Layers       []Descriptor      `json:"layers,omitempty"`
	Manifests    []Descriptor      `json:"manifests,omitempty"` // for indexes
	Annotations  map[string]string `json:"annotations,omitempty"`
	Created      *time.Time        `json:"created,omitempty"`
	Architecture string            `json:"architecture,omitempty"`
	OS           string            `json:"os,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Runtime      *RuntimeConfig    `json:"runtime,omitempty"`
	History      []HistoryEntry    `json:"history,omitempty"`
	Raw          string            `json:"raw,omitempty"` // raw manifest JSON
}

// RuntimeConfig is the container runtime section of an image config.
type RuntimeConfig struct {
	Entrypoint   []string `json:"entrypoint,omitempty"`
	Cmd          []string `json:"cmd,omitempty"`
	WorkingDir   string   `json:"workingDir,omitempty"`
	User         string   `json:"user,omitempty"`
	Env          []string `json:"env,omitempty"`
	ExposedPorts []string `json:"exposedPorts,omitempty"`
}

// HistoryEntry is one Dockerfile step from the image config history.
type HistoryEntry struct {
	CreatedBy  string `json:"createdBy"`
	EmptyLayer bool   `json:"emptyLayer,omitempty"`
}

// TagPage / ManifestPage are one slice of a listing. Next is an opaque cursor;
// empty means the end. Pages are bounded by item count and by a time budget so
// a repository with huge numbers of tags never needs one long request.
type TagPage struct {
	Tags []Tag  `json:"tags"`
	Next string `json:"nextCursor,omitempty"`
}

type ManifestPage struct {
	Manifests []ManifestInfo `json:"manifests"`
	Next      string         `json:"nextCursor,omitempty"`
}

// Target identifies a tag or a manifest. Exactly one of Tag / Digest is used.
type Target struct {
	Repository string `json:"repo"`
	Tag        string `json:"tag,omitempty"`
	Digest     string `json:"digest,omitempty"`
}

// Provider is the extension point for registry backends.
type Provider interface {
	Info() Info
	Ping(ctx context.Context) error
	Repositories(ctx context.Context) ([]string, error)
	// Paged listings (preferred for UIs).
	TagsPage(ctx context.Context, repo, cursor string, limit int) (*TagPage, error)
	ManifestsPage(ctx context.Context, repo, cursor string, limit int) (*ManifestPage, error) // ErrUnsupported if !ManifestListing
	// Single-item lookups: O(1) regardless of repository size. ErrUnsupported means "list instead".
	LookupTag(ctx context.Context, repo, tag string) (*Tag, error)
	LookupManifest(ctx context.Context, repo, digest string) (*ManifestInfo, error)
	// RepoStats returns counters for one repository (ErrUnsupported if !RepoStats capability).
	RepoStats(ctx context.Context, repo string) (*RepoStats, error)
	// Full listings (follow every page; slow on huge repositories, used only as a fallback).
	Tags(ctx context.Context, repo string) ([]Tag, error)
	Manifests(ctx context.Context, repo string) ([]ManifestInfo, error) // ErrUnsupported if !ManifestListing
	Manifest(ctx context.Context, repo, ref string) (*ManifestDetail, error)
	DeleteTag(ctx context.Context, repo, tag string) error
	DeleteManifest(ctx context.Context, repo, digest string) error
	DeleteRepository(ctx context.Context, repo string) error
	SetLock(ctx context.Context, t Target, locked bool) error
}
