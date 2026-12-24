// Package meta defines storage for package metadata. Implementations live in
// subpackages; every implementation must pass the suite in metatest.
package meta

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	// ErrNotFound is returned when a record does not exist.
	ErrNotFound = errors.New("meta: not found")
	// ErrVersionExists is returned when the package already has a version
	// with the same canonical form.
	ErrVersionExists = errors.New("meta: version already exists")
	// ErrInvalid is returned when a record is missing required fields.
	ErrInvalid = errors.New("meta: invalid record")
	// ErrExists is returned when a record with the same unique name (a
	// user's email, a group's name) already exists.
	ErrExists = errors.New("meta: already exists")
	// ErrPackageExists is returned by PublishUpload when the caller required
	// the package to be new and it is not.
	ErrPackageExists = errors.New("meta: package already exists")

	// ErrVersionDeleted is returned when publishing a version that was
	// deleted. A version number is never used for two different archives.
	ErrVersionDeleted = errors.New("meta: version was deleted")
)

// Package is a package known to the registry.
type Package struct {
	Name         string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Discontinued bool
	ReplacedBy   string
}

// Version is one published version of a package.
type Version struct {
	Package string
	// Version is the version exactly as written in the pubspec.
	Version string
	// Canonical is the version with leading zeros removed (see
	// pubsemver.Version.Canonical). It is unique within a package.
	Canonical string
	// Pubspec is the pubspec as a JSON object, as served to clients.
	Pubspec json.RawMessage
	// PubspecYAML is the pubspec file as uploaded. Like Readme, Changelog and
	// Example it is returned by GetVersion but left empty by ListVersions.
	PubspecYAML string
	Readme      string
	Changelog   string
	Example     string
	// ExamplePath is the file in the archive that Example was read from.
	ExamplePath string
	// License is the text of the license file. Like the other long text it
	// is left empty by ListVersions.
	License string
	// Imports are the dart: libraries that the package's own libraries
	// import, such as "io" and "html", sorted.
	Imports []string
	// Analyzed says that ExamplePath, Example, License and Imports were read
	// from the archive. It is false for versions stored before that was done.
	Analyzed bool
	// ArchiveKey is the blob store key of the archive.
	ArchiveKey string
	// ArchiveSHA256 is the hex-encoded SHA-256 of the archive.
	ArchiveSHA256 string
	ArchiveSize   int64
	Uploader      string
	PublishedAt   time.Time
	Retracted     bool
}

// Validate reports whether v has the fields needed to store it.
func (v *Version) Validate() error {
	switch {
	case v.Package == "":
		return errors.Join(ErrInvalid, errors.New("package name is empty"))
	case v.Version == "":
		return errors.Join(ErrInvalid, errors.New("version is empty"))
	case v.Canonical == "":
		return errors.Join(ErrInvalid, errors.New("canonical version is empty"))
	case !json.Valid(v.Pubspec):
		return errors.Join(ErrInvalid, errors.New("pubspec is not valid JSON"))
	case v.ArchiveKey == "":
		return errors.Join(ErrInvalid, errors.New("archive key is empty"))
	case v.ArchiveSHA256 == "":
		return errors.Join(ErrInvalid, errors.New("archive checksum is empty"))
	case v.PublishedAt.IsZero():
		return errors.Join(ErrInvalid, errors.New("published time is zero"))
	}
	return nil
}

// Token scopes. Each includes what the one before it allows. ScopeAdmin adds
// the management API, within what the token's user may do.
const (
	ScopeRead    = "read"
	ScopePublish = "publish"
	ScopeAdmin   = "admin"
)

// ValidScope reports whether s is a token scope.
func ValidScope(s string) bool { return s == ScopeRead || s == ScopePublish || s == ScopeAdmin }

// User roles.
const (
	RoleAdmin  = "admin"  // may do everything
	RoleMember = "member" // may do what grants allow
)

// Where a user's identity comes from.
const (
	SourceLocal = "local"
	SourceOIDC  = "oidc"
)

// User is a person or a service account.
type User struct {
	ID int64
	// Email identifies the user. It is stored in lower case. A service
	// account's need not be a real address.
	Email string
	Name  string
	Role  string
	// Source is where the user was first created from.
	Source string
	// PasswordHash is empty for users who cannot sign in with a password.
	PasswordHash string
	Disabled     bool
	CreatedAt    time.Time
	LastLoginAt  time.Time
}

// NormalizeEmail returns the form in which an email address is stored and
// compared.
func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// Group is a named set of users.
type Group struct {
	ID        int64
	Name      string
	CreatedAt time.Time
}

// Where a group membership comes from.
const (
	MemberManual = "manual" // added by an administrator
	MemberOIDC   = "oidc"   // from the identity provider's group claim
)

// Access levels of a grant. Each includes what the one before it allows.
const (
	LevelRead    = "read"
	LevelPublish = "publish"
	// LevelAdmin also allows managing who has access to the package.
	LevelAdmin = "admin"
)

// ValidLevel reports whether s is an access level.
func ValidLevel(s string) bool { return s == LevelRead || s == LevelPublish || s == LevelAdmin }

// Grant gives a user or a group a level of access to the packages its
// pattern names. Exactly one of UserID and GroupID is set.
type Grant struct {
	ID int64
	// Pattern is a package name, or a pattern in which "*" stands for any
	// run of characters.
	Pattern   string
	UserID    int64
	GroupID   int64
	Level     string
	CreatedAt time.Time
	CreatedBy string
	// User and Group are the email and group name, filled in by the
	// functions that list grants.
	User  string
	Group string
}

// Session is a signed-in browser. ID is a hash of the cookie's value.
type Session struct {
	ID        string
	UserID    int64
	CSRF      string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// AuditEvent records that someone changed something.
type AuditEvent struct {
	ID   int64
	Time time.Time
	// Actor is an email address, "cli" for the command line, or "anonymous".
	Actor string
	// Action names what happened, such as "token.create".
	Action string
	Target string
	// Details is a JSON object.
	Details    json.RawMessage
	RequestID  string
	RemoteAddr string
}

// IndexEntry is what listings and search know about a package. It is
// derived from the package's latest version and can be rebuilt at any time.
type IndexEntry struct {
	Package string
	// Latest is the version shown for the package.
	Latest      string
	Description string
	// License names the license, such as "MIT"; empty if there is none.
	License string
	// PublishedAt is when Latest was published.
	PublishedAt  time.Time
	VersionCount int
	// Tags are lower-case words of the form "kind:value", such as
	// "sdk:flutter", without spaces.
	Tags []string
	// Readme is searched but not returned by reads.
	Readme string
	// CreatedAt is when the package was first published. Set by reads.
	CreatedAt time.Time
}

// Sort orders for SearchIndex.
const (
	SortRelevance = "relevance" // best match first; by name without Text
	SortUpdated   = "updated"   // most recently published first
	SortCreated   = "created"   // newest package first
	SortDownloads = "downloads" // most downloaded since DownloadsSince first
)

// IndexQuery selects packages from the index.
type IndexQuery struct {
	// Text is matched against names, descriptions and READMEs. Every word
	// must match, as a prefix. Empty matches everything.
	Text string
	// Tags must all be present.
	Tags []string
	Sort string
	// DownloadsSince is where counting starts for SortDownloads.
	DownloadsSince time.Time
}

// Analysis is what was read out of a version's archive after it was
// published.
type Analysis struct {
	Example     string
	ExamplePath string
	License     string
	Imports     []string
}

// Download counts downloads of one version on one day.
type Download struct {
	Package string
	Version string
	// Day is any time on the day in question; only its UTC date is used.
	Day   time.Time
	Count int64
}

// DayCount is the number of downloads on one day.
type DayCount struct {
	Day   time.Time // midnight UTC
	Count int64
}

// AuditFilter selects audit events. Zero fields do not filter.
type AuditFilter struct {
	// Before returns only events with a smaller ID, to page backwards.
	Before int64
	Actor  string
	Action string
	Target string
	// Limit is the most events to return; zero means 100.
	Limit int
}

// PublishOptions controls how PublishUpload treats the package.
type PublishOptions struct {
	// RequireNew makes the publish fail with ErrPackageExists if the package
	// already has a version. The caller decided that the uploader may create
	// the package; this stops that decision from being used on a package
	// someone else created in the meantime.
	RequireNew bool
	// OwnerUserID, if not zero, is granted LevelAdmin on the package when
	// this publish creates it.
	OwnerUserID int64
}

// Token is an access token. Only a hash of the secret is stored.
type Token struct {
	ID int64
	// Name says what the token is for, such as "laptop" or "ci".
	Name string
	// UserID is the user the token acts as.
	UserID int64
	// Owner is the user's email address when the token was created.
	Owner string
	// Packages limits the token to packages matching this name or pattern.
	// Empty means no limit.
	Packages string
	// Hash is the hex-encoded SHA-256 of the secret.
	Hash      string
	Scope     string
	CreatedAt time.Time
	// ExpiresAt, LastUsedAt and RevokedAt are zero when not set.
	ExpiresAt  time.Time
	LastUsedAt time.Time
	RevokedAt  time.Time
}

// Upload is an archive that has been received but not yet published. It
// carries the publish flow's state between the upload request and the
// finalize request, which may reach different server processes.
type Upload struct {
	ID         string
	ArchiveKey string
	// Owner and TokenID identify who uploaded the archive.
	Owner   string
	TokenID int64
	Size    int64
	SHA256  string
	// CreatedAt is when the upload was received.
	CreatedAt time.Time
	// Done is set, together with Package and Version, once the upload has
	// been published.
	Done    bool
	Package string
	Version string
	// ErrorCode and ErrorMessage are set when the upload was refused as it
	// arrived. Such an upload has no archive; it exists so that the finalize
	// request can tell the client why, which is the only place the dart
	// client shows a server's message.
	ErrorCode    string
	ErrorMessage string
}

// Failed reports whether the upload was refused on arrival.
func (u *Upload) Failed() bool { return u.ErrorCode != "" }

// Store holds package metadata.
//
// Implementations must be safe for concurrent use. Times are stored with
// microsecond precision and returned in UTC.
type Store interface {
	// GetPackage returns the package, or ErrNotFound.
	GetPackage(ctx context.Context, name string) (Package, error)
	// ListVersions returns every version of the package in the order they
	// were published, or ErrNotFound if the package does not exist. The long
	// text fields are left empty; see Version.
	ListVersions(ctx context.Context, name string) ([]Version, error)
	// GetVersion returns one version, matched on its canonical form, or
	// ErrNotFound.
	GetVersion(ctx context.Context, name, canonical string) (Version, error)
	// CreateVersion records a new version, creating the package on its first
	// version. It is atomic: when several callers race to create the same
	// version exactly one succeeds and the rest get ErrVersionExists.
	CreateVersion(ctx context.Context, v Version) error

	// CreateToken stores a token and returns it with its ID set.
	CreateToken(ctx context.Context, t Token) (Token, error)
	// GetTokenByHash returns the token with the given hash, or ErrNotFound.
	// It returns revoked and expired tokens too; the caller decides.
	GetTokenByHash(ctx context.Context, hash string) (Token, error)
	// GetToken returns the token with the given ID, or ErrNotFound.
	GetToken(ctx context.Context, id int64) (Token, error)
	// ListTokens returns all tokens, oldest first.
	ListTokens(ctx context.Context) ([]Token, error)
	// ListUserTokens returns one user's tokens, oldest first.
	ListUserTokens(ctx context.Context, userID int64) ([]Token, error)
	// RevokeToken marks a token revoked. Revoking an already revoked token
	// keeps the original time. It returns ErrNotFound for an unknown ID.
	RevokeToken(ctx context.Context, id int64, at time.Time) error
	// TouchToken records when a token was last used.
	TouchToken(ctx context.Context, id int64, at time.Time) error

	// CreateUpload records a received archive.
	CreateUpload(ctx context.Context, u Upload) error
	// GetUpload returns an upload, or ErrNotFound.
	GetUpload(ctx context.Context, id string) (Upload, error)
	// PublishUpload turns a pending upload into the published version v, in
	// one atomic step: the version is recorded as in CreateVersion and the
	// upload is marked done. It returns ErrNotFound if the upload does not
	// exist and ErrVersionExists if the version does. If the upload is
	// already done it changes nothing and returns already = true, so a
	// repeated finalize request can be answered like the first. A failed
	// upload cannot be published; that is ErrInvalid. See PublishOptions for
	// ErrPackageExists and the owner's grant.
	PublishUpload(ctx context.Context, uploadID string, v Version, opts PublishOptions) (already bool, err error)
	// DeleteUpload removes an upload. A missing upload is not an error.
	DeleteUpload(ctx context.Context, id string) error
	// ListUploadsBefore returns uploads created before t, oldest first.
	ListUploadsBefore(ctx context.Context, t time.Time) ([]Upload, error)

	// CreateUser stores a user and returns it with its ID set. It returns
	// ErrExists if the email address is taken.
	CreateUser(ctx context.Context, u User) (User, error)
	// GetUser returns the user with the given ID, or ErrNotFound.
	GetUser(ctx context.Context, id int64) (User, error)
	// GetUserByEmail returns the user with the given normalized email
	// address, or ErrNotFound.
	GetUserByEmail(ctx context.Context, email string) (User, error)
	// ListUsers returns all users ordered by email address.
	ListUsers(ctx context.Context) ([]User, error)
	// UpdateUser stores the user's name, role, source, password hash and
	// disabled flag. It returns ErrNotFound for an unknown ID.
	UpdateUser(ctx context.Context, u User) error
	// TouchUserLogin records when a user last signed in.
	TouchUserLogin(ctx context.Context, id int64, at time.Time) error

	// CreateGroup creates a group, or returns ErrExists.
	CreateGroup(ctx context.Context, name string, at time.Time) (Group, error)
	// GetGroup returns the group with the given name, or ErrNotFound.
	GetGroup(ctx context.Context, name string) (Group, error)
	// ListGroups returns all groups ordered by name.
	ListGroups(ctx context.Context) ([]Group, error)
	// DeleteGroup removes a group, its memberships and its grants. It
	// returns ErrNotFound for an unknown name.
	DeleteGroup(ctx context.Context, name string) error
	// AddGroupMember adds a user to a group. Adding a member again changes
	// the membership's source. It returns ErrNotFound if the group or the
	// user does not exist.
	AddGroupMember(ctx context.Context, groupID, userID int64, source string) error
	// RemoveGroupMember removes a user from a group. Not being a member is
	// not an error.
	RemoveGroupMember(ctx context.Context, groupID, userID int64) error
	// ListGroupMembers returns a group's members ordered by email address.
	ListGroupMembers(ctx context.Context, groupID int64) ([]User, error)
	// ListUserGroups returns the groups a user belongs to, ordered by name.
	ListUserGroups(ctx context.Context, userID int64) ([]Group, error)
	// SyncUserGroups makes the user's MemberOIDC memberships match names:
	// the user joins each named group that exists and is not yet a member
	// of, and leaves groups joined this way that are no longer named.
	// MemberManual memberships are left alone.
	SyncUserGroups(ctx context.Context, userID int64, names []string) error

	// PutGrant creates a grant, or changes the level of the existing grant
	// with the same pattern and subject, and returns it.
	PutGrant(ctx context.Context, g Grant) (Grant, error)
	// GetGrant returns the grant with the given ID, or ErrNotFound.
	GetGrant(ctx context.Context, id int64) (Grant, error)
	// DeleteGrant removes a grant, or returns ErrNotFound.
	DeleteGrant(ctx context.Context, id int64) error
	// ListGrants returns all grants ordered by pattern, with User and Group
	// filled in.
	ListGrants(ctx context.Context) ([]Grant, error)
	// ListUserGrants returns the grants that apply to a user: their own and
	// those of the groups they belong to.
	ListUserGrants(ctx context.Context, userID int64) ([]Grant, error)

	// CreateSession stores a session.
	CreateSession(ctx context.Context, s Session) error
	// GetSession returns a session, expired or not, or ErrNotFound.
	GetSession(ctx context.Context, id string) (Session, error)
	// DeleteSession removes a session. A missing session is not an error.
	DeleteSession(ctx context.Context, id string) error
	// DeleteUserSessions removes all of a user's sessions.
	DeleteUserSessions(ctx context.Context, userID int64) error
	// DeleteExpiredSessions removes sessions that expired before t and
	// returns how many.
	DeleteExpiredSessions(ctx context.Context, t time.Time) (int, error)

	// AppendAudit records an event.
	AppendAudit(ctx context.Context, e AuditEvent) error
	// ListAudit returns events, newest first.
	ListAudit(ctx context.Context, f AuditFilter) ([]AuditEvent, error)

	// ListPackageNames returns the name of every package, sorted.
	ListPackageNames(ctx context.Context) ([]string, error)
	// ListUnanalyzed returns up to limit versions whose archives have not
	// been read for Analysis, oldest first, without their long text.
	ListUnanalyzed(ctx context.Context, limit int) ([]Version, error)
	// SetAnalysis stores what was read from a version's archive and marks
	// the version analyzed. It returns ErrNotFound for an unknown version.
	SetAnalysis(ctx context.Context, pkg, canonical string, a Analysis) error

	// PutIndex stores the index entry of a package, replacing any earlier
	// one. It returns ErrNotFound if there is no such package.
	PutIndex(ctx context.Context, e IndexEntry) error
	// SearchIndex returns the names of all packages that match q, in order.
	SearchIndex(ctx context.Context, q IndexQuery) ([]string, error)
	// GetIndex returns the entries of the named packages that have one.
	GetIndex(ctx context.Context, names []string) (map[string]IndexEntry, error)

	// AddDownloads adds to the download counts.
	AddDownloads(ctx context.Context, downloads []Download) error
	// DownloadTotals returns the downloads of each named package since the
	// given day. Packages without downloads are absent.
	DownloadTotals(ctx context.Context, names []string, since time.Time) (map[string]int64, error)
	// DailyDownloads returns a package's downloads per day since the given
	// day, oldest first. Days without downloads are absent.
	DailyDownloads(ctx context.Context, pkg string, since time.Time) ([]DayCount, error)

	// GetUpstreamPackage returns what is cached about an upstream package
	// name, or ErrNotFound if upstream was never asked about it.
	GetUpstreamPackage(ctx context.Context, name string) (UpstreamPackage, error)
	// PutUpstreamPackage stores the answer upstream gave about a name,
	// replacing an earlier one. Cached advisories and archives are kept.
	PutUpstreamPackage(ctx context.Context, p UpstreamPackage) error
	// TouchUpstreamPackage records that upstream confirmed the cached
	// answer. A name that is not cached is ErrNotFound.
	TouchUpstreamPackage(ctx context.Context, name string, checkedAt time.Time) error
	// PutUpstreamAdvisories stores the advisories of a cached package. A
	// name that is not cached is ErrNotFound.
	PutUpstreamAdvisories(ctx context.Context, name string, advisories []byte, checkedAt time.Time) error
	// GetUpstreamArchive returns the record of a cached archive, or
	// ErrNotFound.
	GetUpstreamArchive(ctx context.Context, pkg, version string) (UpstreamArchive, error)
	// PutUpstreamArchive records a cached archive, replacing an earlier
	// record of the same version.
	PutUpstreamArchive(ctx context.Context, a UpstreamArchive) error
	// ListUpstream returns cached upstream packages whose name contains
	// text, by name, and how many there are in all. Names upstream said do
	// not exist are left out.
	ListUpstream(ctx context.Context, text string, limit, offset int) ([]UpstreamSummary, int, error)
	// DeleteUpstreamPackage forgets everything cached about a name and
	// returns the blob keys of its archives, for the caller to delete. A
	// name that is not cached is not an error.
	DeleteUpstreamPackage(ctx context.Context, name string) ([]string, error)
	// UpstreamTotals returns the size of the cache.
	UpstreamTotals(ctx context.Context) (UpstreamTotals, error)

	// SetRetracted marks a version as retracted or takes the mark away.
	// It returns ErrNotFound if there is no such version.
	SetRetracted(ctx context.Context, pkg, canonical string, retracted bool, at time.Time) error

	// SetDiscontinued marks a package as discontinued, optionally naming
	// the package that replaces it, or takes the mark away. It returns
	// ErrNotFound if there is no such package.
	SetDiscontinued(ctx context.Context, pkg string, discontinued bool, replacedBy string, at time.Time) error

	// DeleteVersion removes a version for good and remembers that it
	// existed: publishing it again fails with ErrVersionDeleted. Removing
	// the last version of a package removes the package as DeletePackage
	// does, which gone reports. It returns the version that was removed,
	// for its archive key, or ErrNotFound.
	DeleteVersion(ctx context.Context, pkg, canonical string, at time.Time) (removed Version, gone bool, err error)

	// DeletePackage removes a package with its versions, its search entry,
	// its download counts, the grants on exactly its name and the memory of
	// its deleted versions, so that the name is free again. It returns the
	// versions that were removed, or ErrNotFound.
	DeletePackage(ctx context.Context, name string) ([]Version, error)

	// AddAttempt counts one more attempt for key and returns the count so
	// far. A count starts again at one when the first attempt it holds was
	// made before windowStart.
	AddAttempt(ctx context.Context, key string, at, windowStart time.Time) (int, error)

	// Attempts returns the number of attempts for key since windowStart.
	Attempts(ctx context.Context, key string, windowStart time.Time) (int, error)

	// ClearAttempts forgets the attempts for key.
	ClearAttempts(ctx context.Context, key string) error

	// DeleteAttemptsBefore forgets the counts that started before t.
	DeleteAttemptsBefore(ctx context.Context, t time.Time) error

	// CreateDeviceRequest stores a request of "pubpkg login" that waits to
	// be approved. It returns ErrExists if either code is taken.
	CreateDeviceRequest(ctx context.Context, d DeviceRequest) error
	// GetDeviceRequest returns the request with the given user code.
	GetDeviceRequest(ctx context.Context, userCode string) (DeviceRequest, error)
	// DecideDeviceRequest approves or denies a pending request that has
	// not expired, and returns ErrNotFound if there is none.
	DecideDeviceRequest(ctx context.Context, userCode, status string, userID int64, scope string, now time.Time) error
	// TakeDeviceRequest returns the request the waiting command holds the
	// secret of. One that is decided or has expired is removed as it is
	// returned, so that it is seen only once; a pending one stays.
	TakeDeviceRequest(ctx context.Context, deviceHash string, now time.Time) (DeviceRequest, error)
	// DeleteDeviceRequestsBefore removes requests that expired before t.
	DeleteDeviceRequestsBefore(ctx context.Context, t time.Time) error

	// Ping reports whether the store is usable. It backs the readiness check.
	Ping(ctx context.Context) error
	// Close releases the store's resources.
	Close() error
}

// UpstreamPackage is what is cached about one package name of the upstream
// repository.
type UpstreamPackage struct {
	Name string
	// Found is false if upstream said there is no such package.
	Found bool
	// Listing is the package listing as upstream sent it, a JSON document.
	// It is empty if the package was not found.
	Listing []byte
	// ETag is the validator upstream sent with the listing.
	ETag string
	// FetchedAt is when the listing was last downloaded; CheckedAt is when
	// upstream last confirmed that it is current.
	FetchedAt time.Time
	CheckedAt time.Time
	// Advisories is the security advisories document as upstream sent it,
	// and AdvisoriesCheckedAt when; both zero if never fetched.
	Advisories          []byte
	AdvisoriesCheckedAt time.Time
}

// Validate checks that p can be stored.
func (p UpstreamPackage) Validate() error {
	switch {
	case p.Name == "":
		return errors.Join(ErrInvalid, errors.New("upstream package name is empty"))
	case p.Found && len(p.Listing) == 0:
		return errors.Join(ErrInvalid, errors.New("upstream package has no listing"))
	case p.FetchedAt.IsZero() || p.CheckedAt.IsZero():
		return errors.Join(ErrInvalid, errors.New("upstream package needs the times it was fetched and checked"))
	}
	return nil
}

// UpstreamArchive is the record of an upstream archive in the blob store.
type UpstreamArchive struct {
	Package   string
	Version   string
	SHA256    string
	Size      int64
	BlobKey   string
	FetchedAt time.Time
}

// Validate checks that a can be stored.
func (a UpstreamArchive) Validate() error {
	if a.Package == "" || a.Version == "" || a.SHA256 == "" || a.BlobKey == "" || a.FetchedAt.IsZero() {
		return errors.Join(ErrInvalid, errors.New("upstream archive needs a package, version, checksum, blob key and time"))
	}
	return nil
}

// UpstreamSummary is one line of the list of cached upstream packages.
type UpstreamSummary struct {
	Name      string
	CheckedAt time.Time
	// Archives is how many of the package's archives are cached, and Bytes
	// their total size.
	Archives int
	Bytes    int64
}

// UpstreamTotals is the size of the upstream cache.
type UpstreamTotals struct {
	Packages int
	Archives int
	Bytes    int64
}

// States of a DeviceRequest.
const (
	DevicePending  = "pending"
	DeviceApproved = "approved"
	DeviceDenied   = "denied"
)

// DeviceRequest is a "pubpkg login" that waits for a person to approve it
// in a browser.
type DeviceRequest struct {
	// DeviceHash is the hash of the secret the waiting command holds.
	DeviceHash string
	// UserCode is the short code the person approves.
	UserCode string
	// Client is the address the request came from, shown to the person.
	Client string
	Status string
	// UserID and Scope are set when it is approved.
	UserID    int64
	Scope     string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Limits on DeviceRequests that wait at one time.
const (
	MaxDeviceRequests          = 5000
	MaxDeviceRequestsPerClient = 20
)

// ErrTooMany is returned when a limit on how many of something may exist
// at one time is reached.
var ErrTooMany = errors.New("meta: too many")
