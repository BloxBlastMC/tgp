package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/apierr"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/audit"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/auth"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/authz"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/ci/workflow"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/registry"
)

// The container registry speaks the OCI Distribution API under /v2/.
// Clients authenticate with HTTP Basic (any username; a personal access
// token or a CI job token as the password) or a Bearer token. Pulling
// needs read access to the repository, pushing and deleting need write
// access (or a job token of a trusted run).

type regErr = registry.Error

func regErrorf(status int, code, format string, args ...any) *regErr {
	return registry.Errorf(status, code, format, args...)
}

var (
	errRegNameUnknown = func(name string) *regErr {
		return regErrorf(http.StatusNotFound, registry.CodeNameUnknown, "repository %s not found", name)
	}
	errRegBlobUnknown = func(d string) *regErr {
		return regErrorf(http.StatusNotFound, registry.CodeBlobUnknown, "blob %s not found", d)
	}
	errRegManifestUnknown = func(ref string) *regErr {
		return regErrorf(http.StatusNotFound, registry.CodeManifestUnknown, "manifest %s not found", ref)
	}
	errRegUploadUnknown = regErrorf(http.StatusNotFound, registry.CodeBlobUploadUnknown, "upload not found (it may have expired)")
)

// blobStorageKey is where a registry blob lives in storage. gen is the
// copy's random generation (model.RegistryBlob.Gen): every time a blob is
// stored it goes under a fresh key, so the garbage collector, which deletes
// the key of the row it removed, never deletes a copy stored again since.
// Blobs stored before generations existed have none.
func blobStorageKey(digest, gen string) string {
	key := "registry/blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")
	if gen != "" {
		key += "-" + gen
	}
	return key
}

const (
	// maxOpenUploads caps the blob uploads in progress per repository.
	maxOpenUploads = 32
	// uploadIdleTimeout: an upload no request has touched for this long
	// is abandoned (an interrupted push); starting another upload in the
	// repository discards it, so it doesn't hold quota or an upload slot
	// until the garbage collector expires it a day later.
	uploadIdleTimeout = 15 * time.Minute
	// uploadHeartbeat is how often a request working on an upload marks
	// it active (see regHeartbeat).
	uploadHeartbeat = time.Minute
)

// uploadPrefix is where an upload's parts live; parts sit under the
// repository's ID so deleting the repository removes them.
func uploadPrefix(repoID int64, id string) string {
	return fmt.Sprintf("registry/uploads/%d/%s", repoID, id)
}

// uploadPartKey is where part n of an upload lives. suffix is the part's
// random ID (see regPartIDs); parts written before part IDs existed have
// none.
func uploadPartKey(repoID int64, id string, n int, suffix string) string {
	if suffix == "" {
		return fmt.Sprintf("%s/%d", uploadPrefix(repoID, id), n)
	}
	return fmt.Sprintf("%s/%d-%s", uploadPrefix(repoID, id), n, suffix)
}

// regPartIDs returns the random ID of each of up's parts. Every chunk is
// written under a fresh key, so two requests appending the same part
// never share (or delete) each other's data; the row records the winner.
func regPartIDs(up *model.RegistryUpload) []string {
	ids := make([]string, up.Parts)
	if up.PartIDs != "" {
		copy(ids, strings.Split(up.PartIDs, ","))
	}
	return ids
}

// regTarget is the repository and image a request names.
type regTarget struct {
	name  string // the full repository name from the URL
	repo  *model.Repo
	image string // the part after <namespace>/<repo>, "" for the repo itself
}

// handleRegistry serves /v2/.
func (s *Server) handleRegistry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	route, ok := registry.ParseRoute(r.URL.Path)
	if !ok {
		regErrorf(http.StatusNotFound, registry.CodeUnsupported, "no registry endpoint at %s", r.URL.Path).Write(w, r)
		return
	}
	ctx := r.Context()
	if done, err := s.setupComplete(ctx); err != nil || !done {
		regErrorf(http.StatusServiceUnavailable, registry.CodeUnsupported, "this server hasn't been set up yet").Write(w, r)
		return
	}
	p, rerr := s.registryAuth(r)
	if rerr != nil {
		if rerr.Status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="tgp"`)
		}
		rerr.Write(w, r)
		return
	}
	ctx = context.WithValue(ctx, principalKey, p)
	ctx = context.WithValue(ctx, httpKey, httpPair{w: w, r: r})
	r = r.WithContext(ctx)

	if route.Kind == registry.RouteBase {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
		return
	}
	if route.Kind == registry.RouteCatalog {
		s.regCatalog(w, r, p)
		return
	}
	t, rerr := s.regResolve(ctx, route.Name)
	if rerr != nil {
		rerr.Write(w, r)
		return
	}
	push := !(r.Method == http.MethodGet || r.Method == http.MethodHead)
	if rerr := s.regAccess(ctx, p, t, push); rerr != nil {
		rerr.Write(w, r)
		return
	}
	var err *regErr
	switch route.Kind {
	case registry.RouteBlob:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			err = s.regGetBlob(w, r, t, route.Ref)
		case http.MethodDelete:
			err = s.regDeleteBlob(w, r, t, route.Ref)
		default:
			err = regMethod(r)
		}
	case registry.RouteUploads:
		if r.Method != http.MethodPost {
			err = regMethod(r)
			break
		}
		err = s.regStartUpload(w, r, p, t)
	case registry.RouteUpload:
		switch r.Method {
		case http.MethodGet:
			err = s.regUploadStatus(w, r, t, route.Ref)
		case http.MethodPatch:
			err = s.regPatchUpload(w, r, t, route.Ref)
		case http.MethodPut:
			err = s.regFinishUpload(w, r, t, route.Ref)
		case http.MethodDelete:
			err = s.regCancelUpload(w, r, t, route.Ref)
		default:
			err = regMethod(r)
		}
	case registry.RouteManifest:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			err = s.regGetManifest(w, r, t, route.Ref)
		case http.MethodPut:
			err = s.regPutManifest(w, r, p, t, route.Ref)
		case http.MethodDelete:
			err = s.regDeleteManifest(w, r, p, t, route.Ref)
		default:
			err = regMethod(r)
		}
	case registry.RouteTags:
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			err = regMethod(r)
			break
		}
		err = s.regListTags(w, r, t)
	case registry.RouteReferrers:
		err = regErrorf(http.StatusNotFound, registry.CodeUnsupported, "the referrers API isn't supported")
	}
	if err != nil {
		err.Write(w, r)
	}
}

func regMethod(r *http.Request) *regErr {
	return regErrorf(http.StatusMethodNotAllowed, registry.CodeUnsupported, "%s isn't supported here", r.Method)
}

// registryAuth authenticates a registry request.
func (s *Server) registryAuth(r *http.Request) (*Principal, *regErr) {
	ctx := r.Context()
	token := bearerToken(r)
	if token == "" {
		if _, pw, ok := r.BasicAuth(); ok {
			token = pw
		}
	}
	if token == "" {
		return nil, regErrorf(http.StatusUnauthorized, registry.CodeUnauthorized, "authentication required: log in with a personal access token (docker login)")
	}
	ip := clientIP(r)
	if blocked, _ := s.ipLimiter.Blocked(ip); blocked {
		return nil, regErrorf(http.StatusTooManyRequests, registry.CodeTooManyRequests, "too many failed logins from this address; try again later")
	}
	p, err := s.principalFromToken(ctx, token)
	if err != nil {
		var ae *apierr.Error
		if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
			s.ipLimiter.Fail(ip)
			return nil, regErrorf(http.StatusUnauthorized, registry.CodeUnauthorized, "invalid or expired token")
		}
		s.log.Error("registry: authenticate", "err", err)
		return nil, regErrorf(http.StatusInternalServerError, registry.CodeUnsupported, "internal error")
	}
	if p.User.MustChangePassword {
		return nil, regErrorf(http.StatusForbidden, registry.CodeDenied, "change your temporary password in the web UI first")
	}
	return p, nil
}

// regNamespace is the first path component of image names.
func (s *Server) regNamespace(ctx context.Context) string {
	org, _ := s.loadOrg(ctx)
	name := ""
	if org != nil {
		name = org.Name
	}
	return registry.Namespace(name)
}

// regResolve maps a repository name to a tgp repository and image name.
func (s *Server) regResolve(ctx context.Context, name string) (*regTarget, *regErr) {
	if !registry.ValidName(name) {
		return nil, regErrorf(http.StatusBadRequest, registry.CodeNameInvalid, "invalid repository name %q", name)
	}
	parts := strings.SplitN(name, "/", 3)
	if len(parts) < 2 || parts[0] != s.regNamespace(ctx) {
		return nil, errRegNameUnknown(name)
	}
	repo, err := s.repos.Get(ctx, s.db, parts[1])
	if err != nil {
		return nil, errRegNameUnknown(name)
	}
	t := &regTarget{name: name, repo: repo}
	if len(parts) == 3 {
		t.image = parts[2]
	}
	return t, nil
}

// regAccess checks the caller may pull from (or push to) t.
func (s *Server) regAccess(ctx context.Context, p *Principal, t *regTarget, push bool) *regErr {
	perm, err := authz.RepoPerm(ctx, s.db, p.User, t.repo)
	if err != nil || perm < authz.Read {
		return errRegNameUnknown(t.name)
	}
	if !p.HasScope("read") {
		return regErrorf(http.StatusForbidden, registry.CodeDenied, "this token lacks the read scope")
	}
	if !push {
		return nil
	}
	if t.repo.Archived {
		return regErrorf(http.StatusForbidden, registry.CodeDenied, "the repository is archived")
	}
	if p.Method == MethodJob {
		return jobCanPush(p.Job)
	}
	if perm < authz.Write {
		return regErrorf(http.StatusForbidden, registry.CodeDenied, "pushing needs write access to %s", t.repo.Name)
	}
	if !p.HasScope("write") {
		return regErrorf(http.StatusForbidden, registry.CodeDenied, "this token lacks the write scope")
	}
	return nil
}

// jobCanPush: job tokens publish only from trusted runs (pushes to the
// default branch, manual dispatches, releases), unless the workflow set
// permissions: packages: read or none.
func jobCanPush(j *model.Job) *regErr {
	if !j.Trusted {
		return regErrorf(http.StatusForbidden, registry.CodeDenied,
			"this CI job can't push: only runs for pushes to the default branch, manual dispatches and releases can publish images")
	}
	switch parseDef(j).Packages {
	case workflow.PackagesRead, workflow.PackagesNone:
		return regErrorf(http.StatusForbidden, registry.CodeDenied, "this job's permissions don't allow pushing packages (packages: write)")
	}
	return nil
}

func (s *Server) regImage(ctx context.Context, db bun.IDB, t *regTarget) (*model.RegistryImage, error) {
	img := new(model.RegistryImage)
	err := db.NewSelect().Model(img).Where("repo_id = ? AND name = ?", t.repo.ID, t.image).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return img, err
}

// regEnsureImage returns t's image, creating it.
func (s *Server) regEnsureImage(ctx context.Context, t *regTarget) (*model.RegistryImage, error) {
	if img, err := s.regImage(ctx, s.db, t); img != nil || err != nil {
		return img, err
	}
	now := s.now()
	img := &model.RegistryImage{RepoID: t.repo.ID, Name: t.image, CreatedAt: now, UpdatedAt: now}
	if _, err := s.db.NewInsert().Model(img).On("CONFLICT (repo_id, name) DO NOTHING").Exec(ctx); err != nil {
		return nil, err
	}
	return s.regImage(ctx, s.db, t)
}

func regInternal(s *Server, what string, err error) *regErr {
	s.log.Error("registry: "+what, "err", err)
	return regErrorf(http.StatusInternalServerError, registry.CodeUnsupported, "internal error (%s)", what)
}

// ---- blobs ----

func (s *Server) regGetBlob(w http.ResponseWriter, r *http.Request, t *regTarget, digest string) *regErr {
	ctx := r.Context()
	if !registry.ValidDigest(digest) {
		return regErrorf(http.StatusBadRequest, registry.CodeDigestInvalid, "invalid digest %q (sha256 only)", digest)
	}
	img, err := s.regImage(ctx, s.db, t)
	if err != nil {
		return regInternal(s, "load image", err)
	}
	if img == nil {
		return errRegBlobUnknown(digest)
	}
	b := new(model.RegistryBlob)
	err = s.db.NewSelect().Model(b).Where("rb.digest = ?", digest).
		Where("EXISTS (SELECT 1 FROM registry_image_blobs ib WHERE ib.image_id = ? AND ib.digest = rb.digest)", img.ID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return errRegBlobUnknown(digest)
	} else if err != nil {
		return regInternal(s, "load blob", err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(b.Size, 10))
	h.Set("Docker-Content-Digest", digest)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	rc, err := s.store.Get(ctx, blobStorageKey(digest, b.Gen))
	if err != nil {
		return regInternal(s, "open blob", err)
	}
	defer rc.Close()
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
	return nil
}

// regDeleteBlob unlinks a blob from the image; the garbage collector
// frees it once nothing uses it.
func (s *Server) regDeleteBlob(w http.ResponseWriter, r *http.Request, t *regTarget, digest string) *regErr {
	ctx := r.Context()
	img, err := s.regImage(ctx, s.db, t)
	if err != nil {
		return regInternal(s, "load image", err)
	}
	if img == nil || !registry.ValidDigest(digest) {
		return errRegBlobUnknown(digest)
	}
	res, err := s.db.NewDelete().Model((*model.RegistryImageBlob)(nil)).Where("image_id = ? AND digest = ?", img.ID, digest).Exec(ctx)
	if err != nil {
		return regInternal(s, "unlink blob", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errRegBlobUnknown(digest)
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// regLinkBlob makes an existing blob available in img, checking the quota
// when the blob is new to the repository.
func (s *Server) regLinkBlob(ctx context.Context, t *regTarget, img *model.RegistryImage, digest string, size int64) *regErr {
	linked, err := s.db.NewSelect().Model((*model.RegistryImageBlob)(nil)).Where("image_id = ? AND digest = ?", img.ID, digest).Exists(ctx)
	if err != nil {
		return regInternal(s, "check blob", err)
	}
	if !linked {
		if rerr := s.regCheckQuota(ctx, t.repo, digest, size); rerr != nil {
			return rerr
		}
	}
	if err := s.regUpsertLink(ctx, img.ID, digest); err != nil {
		return regInternal(s, "link blob", err)
	}
	return nil
}

// regUpsertLink links digest to an image, or refreshes the link's
// created_at if it exists: the garbage collector drops links no manifest
// uses a day after created_at, so a link being (re)used by a push in
// progress must restart that grace period.
func (s *Server) regUpsertLink(ctx context.Context, imageID int64, digest string) error {
	link := &model.RegistryImageBlob{ImageID: imageID, Digest: digest, CreatedAt: s.now()}
	_, err := s.db.NewInsert().Model(link).On("CONFLICT (image_id, digest) DO UPDATE").
		Set("created_at = EXCLUDED.created_at").Exec(ctx)
	return err
}

// regCheckQuota fails if adding a blob of size would take the repository
// over its quota. Blobs the repository already has don't count again.
func (s *Server) regCheckQuota(ctx context.Context, repo *model.Repo, digest string, size int64) *regErr {
	rs, err := s.registrySettings(ctx)
	if err != nil {
		return regInternal(s, "settings", err)
	}
	if rs.QuotaMB <= 0 {
		return nil
	}
	used, err := s.regRepoUsage(ctx, repo.ID)
	if err != nil {
		return regInternal(s, "usage", err)
	}
	has, err := s.db.NewSelect().Model((*model.RegistryImageBlob)(nil)).Join("JOIN registry_images AS i ON i.id = rib.image_id").
		Where("i.repo_id = ? AND rib.digest = ?", repo.ID, digest).Exists(ctx)
	if err != nil {
		return regInternal(s, "usage", err)
	}
	if has {
		return nil
	}
	if used+size > mb(rs.QuotaMB) {
		return regErrorf(http.StatusForbidden, registry.CodeDenied,
			"the repository's registry quota is full (%d MiB used of %d MiB; this blob needs %d MiB): delete old images or ask an admin to raise registry quota_mb",
			used>>20, rs.QuotaMB, (size+(1<<20)-1)>>20)
	}
	return nil
}

// regCheckManifestQuota fails if the blobs the repository's manifests use,
// plus blobs, exceed the quota.
func (s *Server) regCheckManifestQuota(ctx context.Context, repo *model.Repo, blobs []string) *regErr {
	rs, err := s.registrySettings(ctx)
	if err != nil {
		return regInternal(s, "settings", err)
	}
	if rs.QuotaMB <= 0 {
		return nil
	}
	q := s.db.NewSelect().Model((*model.RegistryBlob)(nil)).ColumnExpr("SUM(rb.size)").
		Where(`rb.digest IN (SELECT r.digest FROM registry_manifest_refs r JOIN registry_manifests m ON m.id = r.manifest_id
			JOIN registry_images i ON i.id = m.image_id WHERE i.repo_id = ?)`, repo.ID)
	if len(blobs) > 0 {
		q = q.WhereOr("rb.digest IN (?)", bun.List(blobs))
	}
	var used sql.NullInt64
	if err := q.Scan(ctx, &used); err != nil {
		return regInternal(s, "usage", err)
	}
	if used.Int64 > mb(rs.QuotaMB) {
		return regErrorf(http.StatusForbidden, registry.CodeDenied,
			"this image would take the repository's registry storage to %d MiB, over its %d MiB quota: delete old images or ask an admin to raise registry quota_mb",
			(used.Int64+(1<<20)-1)>>20, rs.QuotaMB)
	}
	return nil
}

// regRepoUsage is the size of the distinct blobs a repository's images
// hold.
func (s *Server) regRepoUsage(ctx context.Context, repoID int64) (int64, error) {
	var used sql.NullInt64
	err := s.db.NewSelect().Model((*model.RegistryBlob)(nil)).ColumnExpr("SUM(rb.size)").
		Where("rb.digest IN (SELECT ib.digest FROM registry_image_blobs ib JOIN registry_images i ON i.id = ib.image_id WHERE i.repo_id = ?)", repoID).
		Scan(ctx, &used)
	return used.Int64, err
}

// regOpenUploads counts a repository's uploads in progress and the bytes
// they hold.
func (s *Server) regOpenUploads(ctx context.Context, repoID int64) (int, int64, error) {
	var row struct {
		N     int           `bun:"n"`
		Bytes sql.NullInt64 `bun:"bytes"`
	}
	err := s.db.NewSelect().TableExpr("registry_uploads AS ru").Join("JOIN registry_images AS ri ON ri.id = ru.image_id").
		ColumnExpr("COUNT(*) AS n, SUM(ru.size) AS bytes").Where("ri.repo_id = ?", repoID).Scan(ctx, &row)
	return row.N, row.Bytes.Int64, err
}

// regDropIdleUploads discards a repository's uploads no request has
// touched for uploadIdleTimeout. Each row is deleted only if it's still
// idle, and its parts only after that, so an upload a client resumes at
// that moment keeps its parts (its next chunk then finds it gone). The
// parts go at once (see regDeleteUploadParts).
func (s *Server) regDropIdleUploads(ctx context.Context, repoID int64) error {
	cutoff := s.now().Add(-uploadIdleTimeout)
	var ids []string
	if err := s.db.NewSelect().TableExpr("registry_uploads AS ru").Join("JOIN registry_images AS ri ON ri.id = ru.image_id").
		ColumnExpr("ru.id").Where("ri.repo_id = ? AND ru.updated_at < ?", repoID, cutoff).Scan(ctx, &ids); err != nil {
		return err
	}
	for _, id := range ids {
		res, err := s.db.NewDelete().Model((*model.RegistryUpload)(nil)).Where("id = ? AND updated_at < ?", id, cutoff).Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		s.regDeleteUploadParts(ctx, repoID, id)
	}
	return nil
}

// regDeleteUploadParts deletes everything stored under an upload whose row
// is gone. Unlike other stored objects (see deleteBlobsLater) the parts go
// at once rather than after the grace period: holding them for a day would
// let a client that keeps starting and abandoning uploads fill storage far
// past the quota, which counts only uploads that still exist. The cost is
// that a backup taken while an upload is in progress may lack some of its
// parts; the restored server discards such an upload once it's idle, and
// the client, whose push was long interrupted by then, starts over.
// Upload IDs are random, so nothing is written under the prefix again (a
// request still appending finds the row gone and deletes its own chunk).
// If deleting fails, deleting the repository removes the parts.
func (s *Server) regDeleteUploadParts(ctx context.Context, repoID int64, id string) {
	if err := s.store.DeletePrefix(context.WithoutCancel(ctx), uploadPrefix(repoID, id)); err != nil {
		s.log.Warn("registry: delete upload parts", "upload", id, "err", err)
	}
}

// regHeartbeat marks an upload active (updated_at) every uploadHeartbeat
// until the returned function is called (which waits for it to stop), so
// a request streaming a long chunk or assembling a big blob never has its
// upload taken for abandoned.
func (s *Server) regHeartbeat(ctx context.Context, id string) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		every := uploadHeartbeat
		if s.reg.heartbeat > 0 {
			every = s.reg.heartbeat
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = s.db.NewUpdate().Model((*model.RegistryUpload)(nil)).Set("updated_at = ?", s.now()).Where("id = ?", id).Exec(ctx)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// ---- uploads ----

func (s *Server) uploadURL(t *regTarget, id string) string {
	return "/v2/" + t.name + "/blobs/uploads/" + id
}

func setUploadHeaders(w http.ResponseWriter, loc, id string, size int64) {
	h := w.Header()
	h.Set("Location", loc)
	h.Set("Docker-Upload-UUID", id)
	end := size - 1
	if end < 0 {
		end = 0
	}
	h.Set("Range", "0-"+strconv.FormatInt(end, 10))
	h.Set("Content-Length", "0")
}

func (s *Server) blobCreated(w http.ResponseWriter, t *regTarget, digest string) {
	h := w.Header()
	h.Set("Location", "/v2/"+t.name+"/blobs/"+digest)
	h.Set("Docker-Content-Digest", digest)
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) regStartUpload(w http.ResponseWriter, r *http.Request, p *Principal, t *regTarget) *regErr {
	ctx := r.Context()
	img, err := s.regEnsureImage(ctx, t)
	if err != nil {
		return regInternal(s, "create image", err)
	}
	q := r.URL.Query()
	// Cross-repository mount: link a blob the caller can read elsewhere.
	if d, from := q.Get("mount"), q.Get("from"); d != "" && from != "" && registry.ValidDigest(d) {
		if ok := s.regTryMount(ctx, p, t, img, d, from); ok == nil {
			s.blobCreated(w, t, d)
			return nil
		} else if ok.Code == registry.CodeDenied {
			return ok
		}
		// Not mountable: fall through to a normal upload, as the spec says.
	}
	if err := s.regDropIdleUploads(ctx, t.repo.ID); err != nil {
		return regInternal(s, "expire uploads", err)
	}
	if n, _, err := s.regOpenUploads(ctx, t.repo.ID); err != nil {
		return regInternal(s, "count uploads", err)
	} else if n >= maxOpenUploads {
		return regErrorf(http.StatusTooManyRequests, registry.CodeTooManyRequests,
			"%s already has %d uploads in progress: finish or cancel some first (uploads idle for %d minutes are discarded)",
			t.repo.Name, n, int(uploadIdleTimeout/time.Minute))
	}
	now := s.now()
	up := &model.RegistryUpload{ID: auth.RandomToken(16), ImageID: img.ID, CreatedAt: now, UpdatedAt: now}
	if _, err := s.db.NewInsert().Model(up).Exec(ctx); err != nil {
		return regInternal(s, "create upload", err)
	}
	if d := q.Get("digest"); d != "" {
		// Monolithic upload: the body is the whole blob.
		return s.regCompleteUpload(w, r, t, up, d)
	}
	setUploadHeaders(w, s.uploadURL(t, up.ID), up.ID, 0)
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// regTryMount links digest from the image named from into img. It
// returns nil on success, DENIED when over quota, and another error when
// the blob can't be mounted (the client then uploads it).
func (s *Server) regTryMount(ctx context.Context, p *Principal, t *regTarget, img *model.RegistryImage, digest, from string) *regErr {
	src, rerr := s.regResolve(ctx, from)
	if rerr != nil {
		return rerr
	}
	if rerr := s.regAccess(ctx, p, src, false); rerr != nil {
		return rerr
	}
	srcImg, err := s.regImage(ctx, s.db, src)
	if err != nil || srcImg == nil {
		return errRegBlobUnknown(digest)
	}
	b := new(model.RegistryBlob)
	err = s.db.NewSelect().Model(b).Where("rb.digest = ?", digest).
		Where("EXISTS (SELECT 1 FROM registry_image_blobs ib WHERE ib.image_id = ? AND ib.digest = rb.digest)", srcImg.ID).Scan(ctx)
	if err != nil {
		return errRegBlobUnknown(digest)
	}
	return s.regLinkBlob(ctx, t, img, digest, b.Size)
}

func (s *Server) regLoadUpload(ctx context.Context, t *regTarget, id string) (*model.RegistryUpload, *regErr) {
	img, err := s.regImage(ctx, s.db, t)
	if err != nil {
		return nil, regInternal(s, "load image", err)
	}
	if img == nil {
		return nil, errRegUploadUnknown
	}
	up := new(model.RegistryUpload)
	if err := s.db.NewSelect().Model(up).Where("id = ? AND image_id = ?", id, img.ID).Scan(ctx); err != nil {
		return nil, errRegUploadUnknown
	}
	return up, nil
}

func (s *Server) regUploadStatus(w http.ResponseWriter, r *http.Request, t *regTarget, id string) *regErr {
	up, rerr := s.regLoadUpload(r.Context(), t, id)
	if rerr != nil {
		return rerr
	}
	setUploadHeaders(w, s.uploadURL(t, up.ID), up.ID, up.Size)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// regHash restores an upload's SHA-256 state.
func regHash(up *model.RegistryUpload) (hash.Hash, error) {
	h := sha256.New()
	if len(up.HashState) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(up.HashState); err != nil {
			return nil, err
		}
	}
	return h, nil
}

// regAppend stores the request body as the upload's next part.
func (s *Server) regAppend(r *http.Request, t *regTarget, up *model.RegistryUpload) *regErr {
	ctx := r.Context()
	if cr := r.Header.Get("Content-Range"); cr != "" {
		var start, end int64
		if _, err := fmt.Sscanf(strings.TrimPrefix(cr, "bytes="), "%d-%d", &start, &end); err != nil || start != up.Size || end < start {
			return regErrorf(http.StatusRequestedRangeNotSatisfiable, registry.CodeRangeInvalid, "Content-Range %q doesn't continue the upload at byte %d", cr, up.Size)
		}
	}
	h, err := regHash(up)
	if err != nil {
		return regInternal(s, "restore hash", err)
	}
	rs, err := s.registrySettings(ctx)
	if err != nil {
		return regInternal(s, "settings", err)
	}
	limit, blobLimited := int64(1)<<62, false
	if rs.QuotaMB > 0 {
		// A blob larger than the quota can never be added, so an upload
		// may hold at most the quota. The repository's uploads in
		// progress (this one included) may together hold at most twice
		// the quota, so many open uploads can't each fill it, yet a push
		// interrupted midway (whose uploads stay until they're idle for
		// uploadIdleTimeout) can be retried at once. Completed blobs are
		// checked against the quota when the upload finishes
		// (regCheckQuota).
		_, open, err := s.regOpenUploads(ctx, t.repo.ID)
		if err != nil {
			return regInternal(s, "usage", err)
		}
		quota := mb(rs.QuotaMB)
		limit = max(2*quota-open, 0)
		if own := max(quota-up.Size, 0); own <= limit {
			limit, blobLimited = own, true
		}
	}
	refuse := func() *regErr {
		// The client gives up on the blob; free what the upload holds.
		s.regDropUpload(context.WithoutCancel(ctx), t.repo.ID, up)
		if blobLimited {
			return regErrorf(http.StatusForbidden, registry.CodeDenied,
				"the blob is larger than the repository's %d MiB registry quota", rs.QuotaMB)
		}
		return regErrorf(http.StatusForbidden, registry.CodeDenied,
			"the repository's uploads in progress would hold more than %d MiB (twice its registry quota): finish or cancel them (uploads idle for %d minutes are discarded)",
			2*rs.QuotaMB, int(uploadIdleTimeout/time.Minute))
	}
	declared := r.ContentLength
	if declared > limit {
		return refuse()
	}
	hr := &hashingReader{r: r.Body, h: h, max: limit}
	suffix := auth.RandomToken(8)
	key := uploadPartKey(t.repo.ID, up.ID, up.Parts, suffix)
	// The part's key is this request's own and no row refers to it
	// unless the update below succeeds, so a failed append deletes it at
	// once (not after the grace period: no backup can refer to it).
	cleanup := func() { _ = s.store.Delete(context.WithoutCancel(ctx), key) }
	if err := s.store.Put(ctx, key, hr, declared); err != nil {
		cleanup()
		if hr.n > limit {
			return refuse()
		}
		return regErrorf(http.StatusBadRequest, registry.CodeBlobUploadInvalid, "storing the chunk failed: %v", err)
	}
	if hr.n == 0 {
		cleanup()
		return nil
	}
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		cleanup()
		return regInternal(s, "save hash", err)
	}
	partIDs := strings.Join(append(regPartIDs(up), suffix), ",")
	res, err := s.db.NewUpdate().Model((*model.RegistryUpload)(nil)).
		Set("size = ?, parts = ?, part_ids = ?, hash_state = ?, updated_at = ?", up.Size+hr.n, up.Parts+1, partIDs, state, s.now()).
		Where("id = ? AND size = ? AND parts = ?", up.ID, up.Size, up.Parts).Exec(ctx)
	if err != nil {
		cleanup()
		return regInternal(s, "update upload", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		cleanup()
		return regErrorf(http.StatusConflict, registry.CodeBlobUploadInvalid, "the upload changed concurrently")
	}
	up.Size, up.Parts, up.PartIDs, up.HashState = up.Size+hr.n, up.Parts+1, partIDs, state
	return nil
}

func (s *Server) regPatchUpload(w http.ResponseWriter, r *http.Request, t *regTarget, id string) *regErr {
	up, rerr := s.regLoadUpload(r.Context(), t, id)
	if rerr != nil {
		return rerr
	}
	defer s.regHeartbeat(r.Context(), up.ID)()
	if rerr := s.regAppend(r, t, up); rerr != nil {
		return rerr
	}
	setUploadHeaders(w, s.uploadURL(t, up.ID), up.ID, up.Size)
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (s *Server) regFinishUpload(w http.ResponseWriter, r *http.Request, t *regTarget, id string) *regErr {
	up, rerr := s.regLoadUpload(r.Context(), t, id)
	if rerr != nil {
		return rerr
	}
	return s.regCompleteUpload(w, r, t, up, r.URL.Query().Get("digest"))
}

// regCompleteUpload appends the request body, checks the digest, moves the
// parts into the content-addressed blob and links it to the image.
func (s *Server) regCompleteUpload(w http.ResponseWriter, r *http.Request, t *regTarget, up *model.RegistryUpload, digest string) *regErr {
	ctx := r.Context()
	if !registry.ValidDigest(digest) {
		return regErrorf(http.StatusBadRequest, registry.CodeDigestInvalid, "invalid or missing digest %q (sha256 only)", digest)
	}
	defer s.regHeartbeat(ctx, up.ID)()
	if rerr := s.regAppend(r, t, up); rerr != nil {
		return rerr
	}
	h, err := regHash(up)
	if err != nil {
		return regInternal(s, "restore hash", err)
	}
	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if got != digest {
		s.regDropUpload(context.WithoutCancel(ctx), t.repo.ID, up)
		return regErrorf(http.StatusBadRequest, registry.CodeDigestInvalid, "the uploaded content's digest is %s, not %s", got, digest)
	}
	if rerr := s.regCheckQuota(ctx, t.repo, digest, up.Size); rerr != nil {
		s.regDropUpload(context.WithoutCancel(ctx), t.repo.ID, up)
		return rerr
	}
	// Store the blob, then link it. The garbage collector deletes only
	// blobs nothing links, so once linked, a blob whose row is still there
	// stays; if it collected the row between the two steps, store it again
	// (under a new generation, so the collector deleting the old copy
	// leaves it alone).
	for i := 0; ; i++ {
		if rerr := s.regStoreBlob(ctx, t, up, digest); rerr != nil {
			return rerr
		}
		if i > 0 {
			break
		}
		if err := s.regUpsertLink(ctx, up.ImageID, digest); err != nil {
			return regInternal(s, "link blob", err)
		}
		exists, err := s.db.NewSelect().Model((*model.RegistryBlob)(nil)).Where("digest = ?", digest).Exists(ctx)
		if err != nil {
			return regInternal(s, "check blob", err)
		}
		if exists {
			break
		}
	}
	s.regDropUpload(context.WithoutCancel(ctx), t.repo.ID, up)
	s.blobCreated(w, t, digest)
	return nil
}

// regStoreBlob moves an upload's parts into the content-addressed blob
// unless the blob is already stored. The parts are hashed again on the
// way: blobs are shared by every repository, so content that doesn't match
// its digest must never be recorded as the blob.
//
// The copy goes under a fresh generation key (see blobStorageKey) and is
// recorded only if no row exists: when two uploads of the same blob race,
// the one whose row lost deletes its own copy and nothing else.
func (s *Server) regStoreBlob(ctx context.Context, t *regTarget, up *model.RegistryUpload, digest string) *regErr {
	exists, err := s.db.NewSelect().Model((*model.RegistryBlob)(nil)).Where("digest = ?", digest).Exists(ctx)
	if err != nil {
		return regInternal(s, "check blob", err)
	}
	if exists {
		return nil
	}
	gen := auth.RandomToken(8)
	key := blobStorageKey(digest, gen)
	vr := &verifyingReader{r: &partsReader{ctx: ctx, s: s, repoID: t.repo.ID, up: up}, h: sha256.New(), size: up.Size, digest: digest}
	if err := s.store.Put(ctx, key, vr, up.Size); err != nil {
		// Backends don't commit a failed write; this is a safety net.
		_ = s.store.Delete(context.WithoutCancel(ctx), key)
		if errors.Is(vr.err, errBlobMismatch) {
			s.regDropUpload(context.WithoutCancel(ctx), t.repo.ID, up)
			return regErrorf(http.StatusBadRequest, registry.CodeDigestInvalid, "the stored upload doesn't match digest %s; upload the blob again", digest)
		}
		return regInternal(s, "store blob", err)
	}
	s.regHook("blob-stored", digest, key)
	b := &model.RegistryBlob{Digest: digest, Size: up.Size, Gen: gen, CreatedAt: s.now()}
	res, err := s.db.NewInsert().Model(b).On("CONFLICT (digest) DO NOTHING").Exec(ctx)
	if err != nil {
		// The copy stays: if the insert committed after all, the row
		// needs it (an unrecorded copy only wastes space).
		return regInternal(s, "record blob", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Another upload of the blob recorded its copy first. This copy's
		// generation was never recorded, so it goes at once.
		if err := s.store.Delete(context.WithoutCancel(ctx), key); err != nil {
			s.log.Warn("registry: delete duplicate blob", "digest", digest, "err", err)
		}
	}
	return nil
}

// regHook calls the test hook, if any.
func (s *Server) regHook(event, digest, key string) {
	if h := s.reg.testHook; h != nil {
		h(event, digest, key)
	}
}

var errBlobMismatch = errors.New("registry: content doesn't match its digest")

// verifyingReader passes on exactly size bytes that must hash to digest.
// It holds back the last bytes and fails if they don't match (or there are
// too few), so a storage backend never commits a wrong blob.
type verifyingReader struct {
	r      io.Reader
	h      hash.Hash
	n      int64
	size   int64
	digest string
	err    error
	ok     bool
}

func (v *verifyingReader) verify() error {
	if !v.ok && v.err == nil {
		if "sha256:"+hex.EncodeToString(v.h.Sum(nil)) == v.digest {
			v.ok = true
		} else {
			v.err = errBlobMismatch
		}
	}
	return v.err
}

func (v *verifyingReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.n == v.size {
		if err := v.verify(); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if rem := v.size - v.n; int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	v.n += int64(n)
	if v.n == v.size {
		if err := v.verify(); err != nil {
			return 0, err
		}
		return n, nil
	}
	if err == io.EOF {
		v.err = errBlobMismatch // shorter than recorded
		return 0, v.err
	}
	return n, err
}

// partsReader reads an upload's parts in order.
type partsReader struct {
	ctx    context.Context
	s      *Server
	repoID int64
	up     *model.RegistryUpload
	ids    []string
	n      int
	cur    io.ReadCloser
}

func (p *partsReader) Read(b []byte) (int, error) {
	for {
		if p.cur == nil {
			if p.n >= p.up.Parts {
				return 0, io.EOF
			}
			if p.ids == nil {
				p.ids = regPartIDs(p.up)
			}
			rc, err := p.s.store.Get(p.ctx, uploadPartKey(p.repoID, p.up.ID, p.n, p.ids[p.n]))
			if err != nil {
				return 0, err
			}
			p.cur, p.n = rc, p.n+1
		}
		n, err := p.cur.Read(b)
		if err == io.EOF {
			_ = p.cur.Close()
			p.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

// regDropUpload deletes an upload and then everything stored under it,
// including chunks of requests that lost a race and couldn't clean up.
func (s *Server) regDropUpload(ctx context.Context, repoID int64, up *model.RegistryUpload) {
	res, err := s.db.NewDelete().Model((*model.RegistryUpload)(nil)).Where("id = ?", up.ID).Exec(ctx)
	if err != nil {
		s.log.Warn("registry: drop upload", "upload", up.ID, "err", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return // dropped concurrently, which deletes the parts
	}
	s.regDeleteUploadParts(ctx, repoID, up.ID)
}

func (s *Server) regCancelUpload(w http.ResponseWriter, r *http.Request, t *regTarget, id string) *regErr {
	up, rerr := s.regLoadUpload(r.Context(), t, id)
	if rerr != nil {
		return rerr
	}
	s.regDropUpload(r.Context(), t.repo.ID, up)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---- manifests ----

func (s *Server) regFindManifest(ctx context.Context, img *model.RegistryImage, ref string) (*model.RegistryManifest, error) {
	m := new(model.RegistryManifest)
	q := s.db.NewSelect().Model(m).Where("rm.image_id = ?", img.ID)
	if registry.ValidDigest(ref) {
		q = q.Where("rm.digest = ?", ref)
	} else {
		q = q.Where("rm.id = (SELECT manifest_id FROM registry_tags WHERE image_id = ? AND name = ?)", img.ID, ref)
	}
	err := q.Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return m, err
}

func (s *Server) regGetManifest(w http.ResponseWriter, r *http.Request, t *regTarget, ref string) *regErr {
	ctx := r.Context()
	img, err := s.regImage(ctx, s.db, t)
	if err != nil {
		return regInternal(s, "load image", err)
	}
	if img == nil {
		return errRegManifestUnknown(ref)
	}
	m, err := s.regFindManifest(ctx, img, ref)
	if err != nil {
		return regInternal(s, "load manifest", err)
	}
	if m == nil {
		return errRegManifestUnknown(ref)
	}
	h := w.Header()
	h.Set("Content-Type", m.MediaType)
	h.Set("Content-Length", strconv.Itoa(len(m.Content)))
	h.Set("Docker-Content-Digest", m.Digest)
	h.Set("ETag", `"`+m.Digest+`"`)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(m.Content)
	}
	return nil
}

// pushedBy is who a push is attributed to: the user, or for a job token the
// run's actor (and the job).
func (s *Server) pushedBy(ctx context.Context, p *Principal) (user *int64, job *int64) {
	if p.Method != MethodJob {
		id := p.User.ID
		return &id, nil
	}
	jid := p.Job.ID
	run, err := loadRunByID(ctx, s.db, p.Job.RunID)
	if err == nil && run.ActorID != nil {
		return run.ActorID, &jid
	}
	return nil, &jid
}

func (s *Server) regPutManifest(w http.ResponseWriter, r *http.Request, p *Principal, t *regTarget, ref string) *regErr {
	ctx := r.Context()
	isDigest := registry.ValidDigest(ref)
	if !isDigest && !registry.ValidTag(ref) {
		return regErrorf(http.StatusBadRequest, registry.CodeManifestInvalid, "invalid tag %q", ref)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, registry.MaxManifestBytes+1))
	if err != nil {
		return regErrorf(http.StatusBadRequest, registry.CodeManifestInvalid, "reading the manifest failed: %v", err)
	}
	if len(body) > registry.MaxManifestBytes {
		return regErrorf(http.StatusRequestEntityTooLarge, registry.CodeSizeInvalid, "manifests are limited to %d MiB", registry.MaxManifestBytes>>20)
	}
	man, mediaType, err := registry.ParseManifest(r.Header.Get("Content-Type"), body)
	if err != nil {
		return regErrorf(http.StatusBadRequest, registry.CodeManifestInvalid, "%v", err)
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if isDigest && ref != digest {
		return regErrorf(http.StatusBadRequest, registry.CodeDigestInvalid, "the manifest's digest is %s, not %s", digest, ref)
	}
	img, err := s.regEnsureImage(ctx, t)
	if err != nil {
		return regInternal(s, "create image", err)
	}
	// Everything the manifest references must already be in the image.
	refs := map[string]string{}
	var imageSize int64
	platforms := []string{}
	if registry.IsIndex(mediaType) {
		// The child manifests are checked in the transaction below.
		for _, d := range man.Manifests {
			refs[d.Digest] = "manifest"
			if ps := d.Platform.String(); ps != "" {
				platforms = append(platforms, ps)
			}
		}
	} else {
		// The blobs are checked in the transaction below.
		for _, d := range man.Blobs() {
			refs[d] = "blob"
		}
		imageSize = man.Size()
		// Uploads check the quota one blob at a time and can race; the
		// manifest makes the image real, so check what it adds in full.
		if rerr := s.regCheckManifestQuota(ctx, t.repo, man.Blobs()); rerr != nil {
			return rerr
		}
	}
	user, job := s.pushedBy(ctx, p)
	now := s.now()
	created := false
	var m *model.RegistryManifest
	var missing *regErr
	errMissing := errors.New("missing blob")
	s.regHook("manifest-put", digest, "")
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// An index's child manifests must be in the image. Checked here,
		// in the transaction that adds the index's references, so that a
		// manifest delete or the garbage collector can't remove a child
		// between the check and the commit: they lock the manifests they
		// delete and re-check that no index lists them (see
		// regLockManifestsQuery). On PostgreSQL the children are locked
		// FOR SHARE until commit; SQLite runs one transaction at a time.
		if registry.IsIndex(mediaType) {
			var children []model.RegistryManifest
			digests := make([]string, 0, len(man.Manifests))
			for _, d := range man.Manifests {
				digests = append(digests, d.Digest)
			}
			if len(digests) > 0 {
				if err := regChildManifestsQuery(tx, s.db.IsPostgres(), &children, img.ID, sortedUnique(digests)).Scan(ctx); err != nil {
					return err
				}
			}
			sizes := make(map[string]int64, len(children))
			for _, c := range children {
				sizes[c.Digest] = c.ImageSize
			}
			imageSize = 0
			for _, d := range man.Manifests {
				size, ok := sizes[d.Digest]
				if !ok {
					missing = regErrorf(http.StatusBadRequest, registry.CodeManifestBlobUnknown, "the index lists manifest %s, which isn't in %s; push it first", d.Digest, t.name)
					return errMissing
				}
				imageSize += size
			}
		}
		// Every blob must be linked to the image and stored. Touching the
		// link restarts its garbage-collection grace period, and inside
		// the transaction that adds the references it can't be collected
		// between the check and the commit.
		//
		// The links are updated in digest order: on PostgreSQL each
		// update locks its row until commit, and pushes sharing blobs
		// must lock them in the same order (as regTouchLinks does) or
		// they can deadlock.
		var blobs []string
		if !registry.IsIndex(mediaType) {
			blobs = sortedUnique(man.Blobs())
		}
		for _, d := range blobs {
			res, err := tx.NewUpdate().Model((*model.RegistryImageBlob)(nil)).Set("created_at = ?", now).
				Where("image_id = ? AND digest = ?", img.ID, d).Exec(ctx)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			stored := false
			if n > 0 {
				if stored, err = tx.NewSelect().Model((*model.RegistryBlob)(nil)).Where("digest = ?", d).Exists(ctx); err != nil {
					return err
				}
			}
			if !stored {
				missing = regErrorf(http.StatusBadRequest, registry.CodeManifestBlobUnknown, "blob %s isn't in %s; push it first", d, t.name)
				return errMissing
			}
		}
		m = new(model.RegistryManifest)
		err := tx.NewSelect().Model(m).Where("image_id = ? AND digest = ?", img.ID, digest).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			created = true
			artifact := man.ArtifactType
			if artifact == "" && man.Config != nil && !strings.HasPrefix(man.Config.MediaType, "application/vnd.oci.image.config") &&
				!strings.HasPrefix(man.Config.MediaType, "application/vnd.docker.container.image") {
				artifact = man.Config.MediaType
			}
			m = &model.RegistryManifest{ImageID: img.ID, Digest: digest, MediaType: mediaType, ArtifactType: artifact,
				Size: int64(len(body)), ImageSize: imageSize, Platforms: mustJSON(platforms), Content: body,
				PushedByID: user, PushedByJob: job, CreatedAt: now}
			if _, err := tx.NewInsert().Model(m).Exec(ctx); err != nil {
				return err
			}
			for d, kind := range refs {
				if _, err := tx.NewInsert().Model(&model.RegistryManifestRef{ManifestID: m.ID, Digest: d, Kind: kind}).
					On("CONFLICT (manifest_id, digest) DO NOTHING").Exec(ctx); err != nil {
					return err
				}
			}
		} else if err != nil {
			return err
		}
		if !isDigest {
			tag := &model.RegistryTag{ImageID: img.ID, Name: ref, ManifestID: m.ID, CreatedAt: now, UpdatedAt: now}
			if _, err := tx.NewInsert().Model(tag).On("CONFLICT (image_id, name) DO UPDATE").
				Set("manifest_id = EXCLUDED.manifest_id, updated_at = EXCLUDED.updated_at").Exec(ctx); err != nil {
				return err
			}
		}
		_, err = tx.NewUpdate().Model((*model.RegistryImage)(nil)).Set("updated_at = ?", now).Where("id = ?", img.ID).Exec(ctx)
		return err
	})
	if errors.Is(err, errMissing) {
		return missing
	}
	if err != nil {
		return regInternal(s, "store manifest", err)
	}
	if !isDigest || created {
		tag := ""
		if !isDigest {
			tag = ref
		}
		s.hooksPackage(ctx, t, m, tag, "published", userOrNil(p))
	}
	h := w.Header()
	h.Set("Location", "/v2/"+t.name+"/manifests/"+digest)
	h.Set("Docker-Content-Digest", digest)
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return nil
}

// userOrNil is the acting user for webhooks (nil, the bot, for job tokens).
func userOrNil(p *Principal) *model.User {
	if p == nil || p.Method == MethodJob {
		return nil
	}
	return p.User
}

func (s *Server) regDeleteManifest(w http.ResponseWriter, r *http.Request, p *Principal, t *regTarget, ref string) *regErr {
	ctx := r.Context()
	img, err := s.regImage(ctx, s.db, t)
	if err != nil {
		return regInternal(s, "load image", err)
	}
	if img == nil {
		return errRegManifestUnknown(ref)
	}
	if registry.ValidDigest(ref) {
		m, err := s.regFindManifest(ctx, img, ref)
		if err != nil {
			return regInternal(s, "load manifest", err)
		}
		if m == nil {
			return errRegManifestUnknown(ref)
		}
		if err := s.deleteManifest(ctx, t, m); errors.Is(err, errManifestListed) {
			return regErrorf(http.StatusConflict, registry.CodeDenied, "manifest %s is listed by an index in %s; delete the index first", ref, t.name)
		} else if err != nil {
			return regInternal(s, "delete manifest", err)
		}
		_ = s.record(ctx, s.db, audit.PackageDelete, "package", t.name+"@"+ref, map[string]any{"repo": t.repo.Name, "image": t.image, "digest": ref})
	} else {
		m, err := s.regFindManifest(ctx, img, ref)
		if err != nil {
			return regInternal(s, "load manifest", err)
		}
		if m == nil {
			return errRegManifestUnknown(ref)
		}
		if _, err := s.db.NewDelete().Model((*model.RegistryTag)(nil)).Where("image_id = ? AND name = ?", img.ID, ref).Exec(ctx); err != nil {
			return regInternal(s, "delete tag", err)
		}
		_ = s.record(ctx, s.db, audit.PackageDelete, "package", t.name+":"+ref, map[string]any{"repo": t.repo.Name, "image": t.image, "tag": ref})
		s.hooksPackage(ctx, t, m, ref, "deleted", userOrNil(p))
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// errManifestListed: the manifest can't be deleted while an index in its
// image lists it.
var errManifestListed = errors.New("registry: the manifest is listed by an index")

// deleteManifest removes a manifest and its tags, or fails with
// errManifestListed if an index in the image lists it. Blobs stay until
// the garbage collector finds them unused.
func (s *Server) deleteManifest(ctx context.Context, t *regTarget, m *model.RegistryManifest) error {
	pg := s.db.IsPostgres()
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := regTouchLinks(ctx, tx, pg, s.now(), []int64{m.ID}); err != nil {
			return err
		}
		if pg {
			var ids []int64
			if err := regLockManifestsQuery(tx, []int64{m.ID}).Scan(ctx, &ids); err != nil {
				return err
			}
		}
		listed, err := tx.NewSelect().Model((*model.RegistryManifest)(nil)).Where("rm.id = ?", m.ID).Where(regListedByIndex).Exists(ctx)
		if err != nil {
			return err
		}
		if listed {
			return errManifestListed
		}
		_, err = tx.NewDelete().Model((*model.RegistryManifest)(nil)).Where("rm.id = ?", m.ID).Exec(ctx)
		return err
	})
	if err != nil {
		return err
	}
	s.hooksPackage(ctx, t, m, "", "deleted", userOrNil(principal(ctx)))
	return nil
}

// regTouchLinks restarts the garbage-collection grace period of the blob
// links the given manifests use. Called before deleting manifests: a
// client re-pushing the image right after sees the layers still there
// (HEAD succeeds) and skips uploading them, so they must survive until
// its manifest arrives.
//
// Call it in a transaction. On PostgreSQL the links are first locked in
// (image, digest) order, the order manifest pushes update them in, since
// a single UPDATE locks rows in whatever order it scans them and could
// deadlock with a push. (SQLite runs one transaction at a time.)
func regTouchLinks(ctx context.Context, tx bun.IDB, pg bool, now time.Time, manifestIDs []int64) error {
	if pg {
		var n []int64
		if err := regLockLinksQuery(tx, manifestIDs).Scan(ctx, &n); err != nil {
			return err
		}
	}
	_, err := tx.NewUpdate().Model((*model.RegistryImageBlob)(nil)).Set("created_at = ?", now).
		Where(regLinksUsedBy, bun.List(manifestIDs)).Exec(ctx)
	return err
}

// regLinksUsedBy matches the blob links (rib) the manifests (?) use.
const regLinksUsedBy = `EXISTS (SELECT 1 FROM registry_manifest_refs r JOIN registry_manifests m ON m.id = r.manifest_id
	WHERE m.id IN (?) AND m.image_id = rib.image_id AND r.digest = rib.digest)`

// regLockLinksQuery locks (PostgreSQL) the blob links the manifests use in
// (image, digest) order.
func regLockLinksQuery(tx bun.IDB, manifestIDs []int64) *bun.SelectQuery {
	return tx.NewSelect().Model((*model.RegistryImageBlob)(nil)).ColumnExpr("rib.image_id").
		Where(regLinksUsedBy, bun.List(manifestIDs)).Order("rib.image_id", "rib.digest").For("UPDATE OF rib")
}

// regListedByIndex matches the manifests (rm) an index in their image
// lists. The registry_manifest_refs rows of an index name its children by
// digest, without a foreign key, so whatever deletes a manifest checks
// this in the deleting transaction, after regLockManifestsQuery.
const regListedByIndex = `EXISTS (SELECT 1 FROM registry_manifest_refs r JOIN registry_manifests p ON p.id = r.manifest_id
	WHERE p.image_id = rm.image_id AND r.digest = rm.digest AND r.kind = 'manifest')`

// regLockManifestsQuery locks (PostgreSQL) manifests about to be deleted,
// in id order. An index push holds its children FOR SHARE until it
// commits (see regChildManifestsQuery), so this waits for it, and under
// READ COMMITTED the statements after it see the index's references: the
// regListedByIndex check must be a later statement than the lock, since a
// single DELETE checks its subqueries against the snapshot it started
// with. Conversely an index push that starts after the lock waits for the
// delete to commit and then no longer finds the child.
//
// Call it after regTouchLinks: blob links are locked before manifests,
// the order a manifest push takes them in.
func regLockManifestsQuery(tx bun.IDB, ids []int64) *bun.SelectQuery {
	return tx.NewSelect().Model((*model.RegistryManifest)(nil)).Column("rm.id").
		Where("rm.id IN (?)", bun.List(ids)).Order("rm.id").For("UPDATE")
}

// regChildManifestsQuery loads the image's manifests with the given
// digests (an index's children) into dest, locked FOR SHARE in id order on
// PostgreSQL, the order regLockManifestsQuery locks them in.
func regChildManifestsQuery(tx bun.IDB, pg bool, dest *[]model.RegistryManifest, imageID int64, digests []string) *bun.SelectQuery {
	q := tx.NewSelect().Model(dest).Column("rm.id", "rm.digest", "rm.image_size").
		Where("rm.image_id = ? AND rm.digest IN (?)", imageID, bun.List(digests)).Order("rm.id")
	if pg {
		q = q.For("SHARE")
	}
	return q
}

// sortedUnique returns the distinct strings of ss, sorted.
func sortedUnique(ss []string) []string {
	out := append([]string(nil), ss...)
	sort.Strings(out)
	return slices.Compact(out)
}

// ---- tags and catalog ----

// pageParams reads n and last; n is capped at 1000.
func regPageParams(r *http.Request) (int, string, *regErr) {
	q := r.URL.Query()
	n := 1000
	if v := q.Get("n"); v != "" {
		i, err := strconv.Atoi(v)
		if err != nil || i < 0 {
			return 0, "", regErrorf(http.StatusBadRequest, registry.CodeUnsupported, "n must be a non-negative number")
		}
		n = min(i, 1000)
	}
	return n, q.Get("last"), nil
}

func writePage(w http.ResponseWriter, r *http.Request, base string, items []string, n int, last string, body func([]string) any) {
	sort.Strings(items)
	start := 0
	if last != "" {
		start = sort.SearchStrings(items, last)
		if start < len(items) && items[start] == last {
			start++
		}
	}
	end := min(start+n, len(items))
	page := items[start:end]
	if page == nil {
		page = []string{}
	}
	if end < len(items) && len(page) > 0 {
		w.Header().Set("Link", fmt.Sprintf(`<%s?n=%d&last=%s>; rel="next"`, base, n, url.QueryEscape(page[len(page)-1])))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(body(page))
	}
}

func (s *Server) regListTags(w http.ResponseWriter, r *http.Request, t *regTarget) *regErr {
	ctx := r.Context()
	n, last, rerr := regPageParams(r)
	if rerr != nil {
		return rerr
	}
	img, err := s.regImage(ctx, s.db, t)
	if err != nil {
		return regInternal(s, "load image", err)
	}
	if img == nil {
		return errRegNameUnknown(t.name)
	}
	var tags []string
	if err := s.db.NewSelect().Model((*model.RegistryTag)(nil)).Column("name").Where("image_id = ?", img.ID).Scan(ctx, &tags); err != nil {
		return regInternal(s, "list tags", err)
	}
	writePage(w, r, "/v2/"+t.name+"/tags/list", tags, n, last, func(page []string) any {
		return map[string]any{"name": t.name, "tags": page}
	})
	return nil
}

func (s *Server) regCatalog(w http.ResponseWriter, r *http.Request, p *Principal) {
	ctx := r.Context()
	n, last, rerr := regPageParams(r)
	if rerr != nil {
		rerr.Write(w, r)
		return
	}
	var rows []struct {
		Repo  string `bun:"repo"`
		Image string `bun:"image"`
	}
	q := s.db.NewSelect().TableExpr("registry_images AS ri").Join("JOIN repos AS r ON r.id = ri.repo_id").
		ColumnExpr("r.name AS repo, ri.name AS image")
	q = authz.VisibleRepos(q, p.User)
	if err := q.Scan(ctx, &rows); err != nil {
		regInternal(s, "catalog", err).Write(w, r)
		return
	}
	ns := s.regNamespace(ctx)
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, registry.ImagePath(ns, row.Repo, row.Image))
	}
	writePage(w, r, "/v2/_catalog", names, n, last, func(page []string) any {
		return map[string]any{"repositories": page}
	})
}
