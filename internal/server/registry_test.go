package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/api/apigen"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/ci/runnerapi"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/storage"
)

type specT = runnerapi.JobSpec

// regEnv is a prEnv plus registry helpers.
type regEnv struct {
	*prEnv
	host string
}

func newRegEnv(t *testing.T) *regEnv {
	p := newPREnv(t)
	u, _ := url.Parse(p.ts.URL)
	return &regEnv{prEnv: p, host: u.Host}
}

func (e *regEnv) ref(t *testing.T, s string) name.Reference {
	t.Helper()
	r, err := name.ParseReference(e.host+"/"+s, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func basic(tok string) remote.Option {
	return remote.WithAuth(&authn.Basic{Username: "whoever", Password: tok})
}

func regCode(err error) string {
	var te *transport.Error
	if errors.As(err, &te) && len(te.Errors) > 0 {
		return string(te.Errors[0].Code)
	}
	if errors.As(err, &te) {
		return fmt.Sprintf("HTTP %d", te.StatusCode)
	}
	return ""
}

// raw sends a registry request.
func (e *regEnv) raw(method, path, tok string, body []byte, hdr map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(body))
	if tok != "" {
		req.SetBasicAuth("x", tok)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func TestRegistryPushPullDelete(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken

	// Unauthenticated requests get a Basic challenge.
	res, _ := e.raw("GET", "/v2/", "", nil, nil)
	if res.StatusCode != 401 || !strings.Contains(res.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("challenge: %d %v", res.StatusCode, res.Header)
	}
	if res, _ := e.raw("GET", "/v2/", tok, nil, nil); res.StatusCode != 200 || res.Header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Fatalf("ping: %d", res.StatusCode)
	}

	img, err := random.Image(2048, 3)
	if err != nil {
		t.Fatal(err)
	}
	ref := e.ref(t, "bloxblast/game/issues:g1a2b3c4d5e6f")
	if err := remote.Write(ref, img, basic(tok)); err != nil {
		t.Fatalf("push: %v", err)
	}
	if err := remote.Tag(ref.Context().Tag("master"), img, basic(tok)); err != nil {
		t.Fatalf("tag: %v", err)
	}
	// The repository itself can hold an image too (no name).
	if err := remote.Write(e.ref(t, "bloxblast/game:latest"), img, basic(tok)); err != nil {
		t.Fatalf("push to repo root: %v", err)
	}

	// Pull as the tester (read access) and compare digests.
	tomTok := e.createToken(e.tom, "read")
	got, err := remote.Image(ref, basic(tomTok))
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	want, _ := img.Digest()
	if d, _ := got.Digest(); d != want {
		t.Fatalf("digest %s != %s", d, want)
	}
	layers, _ := got.Layers()
	for _, l := range layers {
		rc, err := l.Compressed()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, rc); err != nil {
			t.Fatalf("layer: %v", err)
		}
		rc.Close()
	}
	tags, err := remote.List(ref.Context(), basic(tomTok))
	if err != nil || strings.Join(tags, ",") != "g1a2b3c4d5e6f,master" {
		t.Fatalf("tags: %v %v", tags, err)
	}
	// tags/list pagination.
	res, body := e.raw("GET", "/v2/bloxblast/game/issues/tags/list?n=1", tomTok, nil, nil)
	if res.StatusCode != 200 || !strings.Contains(string(body), `"tags":["g1a2b3c4d5e6f"]`) || !strings.Contains(res.Header.Get("Link"), "last=g1a2b3c4d5e6f") {
		t.Fatalf("page 1: %s %v", body, res.Header)
	}
	if _, body := e.raw("GET", "/v2/bloxblast/game/issues/tags/list?n=1&last=g1a2b3c4d5e6f", tomTok, nil, nil); !strings.Contains(string(body), `"tags":["master"]`) {
		t.Fatalf("page 2: %s", body)
	}
	// Catalog lists the images the caller can see.
	if _, body := e.raw("GET", "/v2/_catalog", tomTok, nil, nil); !strings.Contains(string(body), `"bloxblast/game","bloxblast/game/issues"`) {
		t.Fatalf("catalog: %s", body)
	}

	// Testers can't push; read-only tokens can't either.
	if err := remote.Write(e.ref(t, "bloxblast/game/issues:tom"), img, basic(tomTok)); regCode(err) != "DENIED" {
		t.Fatalf("tester push: %v", err)
	}
	miaRead := e.createToken(e.mia, "read")
	if err := remote.Write(e.ref(t, "bloxblast/game/issues:ro"), img, basic(miaRead)); regCode(err) != "DENIED" {
		t.Fatalf("read-only token push: %v", err)
	}
	// Wrong namespace or unknown repo: NAME_UNKNOWN.
	if _, err := remote.Image(e.ref(t, "other/game/issues:master"), basic(tok)); regCode(err) != "NAME_UNKNOWN" && regCode(err) != "MANIFEST_UNKNOWN" {
		t.Fatalf("wrong namespace: %v", err)
	}
	if _, err := remote.Image(e.ref(t, "bloxblast/nope:master"), basic(tok)); regCode(err) != "NAME_UNKNOWN" {
		t.Fatalf("unknown repo: %v", err)
	}
	// Bad credentials.
	if _, err := remote.Image(ref, basic("tgp_pat_bogus")); err == nil {
		t.Fatal("bogus token pulled")
	}

	// Delete a tag, then the manifest.
	if err := remote.Delete(ref.Context().Tag("master"), basic(tok)); err != nil {
		t.Fatalf("delete tag: %v", err)
	}
	if tags, _ := remote.List(ref.Context(), basic(tok)); strings.Join(tags, ",") != "g1a2b3c4d5e6f" {
		t.Fatalf("tags after delete: %v", tags)
	}
	if err := remote.Delete(ref.Context().Digest(want.String()), basic(tok)); err != nil {
		t.Fatalf("delete manifest: %v", err)
	}
	if _, err := remote.Image(ref, basic(tok)); regCode(err) != "MANIFEST_UNKNOWN" {
		t.Fatalf("pull after delete: %v", err)
	}
}

func TestRegistryIndexAndChunkedUpload(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	idx, err := random.Index(1024, 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	ref := e.ref(t, "bloxblast/game/multi:v1")
	if err := remote.WriteIndex(ref, idx, basic(tok)); err != nil {
		t.Fatalf("push index: %v", err)
	}
	got, err := remote.Index(ref, basic(tok))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := mustDigest(t, got), mustDigest(t, idx); a != b {
		t.Fatalf("index digest %s != %s", a, b)
	}

	// A blob in two chunks, by hand.
	data := bytes.Repeat([]byte("tgp-registry-"), 1000)
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	res, _ := e.raw("POST", "/v2/bloxblast/game/chunks/blobs/uploads/", tok, nil, nil)
	if res.StatusCode != 202 {
		t.Fatalf("start: %d", res.StatusCode)
	}
	loc := res.Header.Get("Location")
	half := len(data) / 2
	res, _ = e.raw("PATCH", loc, tok, data[:half], map[string]string{"Content-Range": fmt.Sprintf("0-%d", half-1)})
	if res.StatusCode != 202 || res.Header.Get("Range") != fmt.Sprintf("0-%d", half-1) {
		t.Fatalf("chunk 1: %d %v", res.StatusCode, res.Header)
	}
	// A chunk that doesn't continue the upload is refused.
	if res, _ := e.raw("PATCH", loc, tok, data[half:], map[string]string{"Content-Range": "5-10"}); res.StatusCode != 416 {
		t.Fatalf("bad range: %d", res.StatusCode)
	}
	res, _ = e.raw("PATCH", loc, tok, data[half:], map[string]string{"Content-Range": fmt.Sprintf("%d-%d", half, len(data)-1)})
	if res.StatusCode != 202 {
		t.Fatalf("chunk 2: %d", res.StatusCode)
	}
	if res, _ := e.raw("GET", loc, tok, nil, nil); res.StatusCode != 204 || res.Header.Get("Range") != fmt.Sprintf("0-%d", len(data)-1) {
		t.Fatalf("status: %d %v", res.StatusCode, res.Header)
	}
	res, body := e.raw("PUT", loc+"?digest="+digest, tok, nil, nil)
	if res.StatusCode != 201 || res.Header.Get("Docker-Content-Digest") != digest {
		t.Fatalf("finish: %d %s", res.StatusCode, body)
	}
	res, body = e.raw("GET", "/v2/bloxblast/game/chunks/blobs/"+digest, e.createToken(e.tom, "read"), nil, nil)
	if res.StatusCode != 200 || !bytes.Equal(body, data) {
		t.Fatalf("blob: %d %d bytes", res.StatusCode, len(body))
	}
	// A wrong digest is rejected and the upload discarded.
	res, _ = e.raw("POST", "/v2/bloxblast/game/chunks/blobs/uploads/?digest=sha256:"+strings.Repeat("0", 64), tok, []byte("other"), nil)
	if res.StatusCode != 400 {
		t.Fatalf("wrong digest: %d", res.StatusCode)
	}

	// Cross-repository mount into another tgp repository.
	e.admin.mustDo("POST", "/repos", map[string]any{"name": "finance", "auto_init": true}, 201)
	res, _ = e.raw("POST", "/v2/bloxblast/finance/blobs/uploads/?mount="+digest+"&from=bloxblast/game/chunks", tok, nil, nil)
	if res.StatusCode != 201 {
		t.Fatalf("mount: %d", res.StatusCode)
	}
	if res, _ := e.raw("HEAD", "/v2/bloxblast/finance/blobs/"+digest, tok, nil, nil); res.StatusCode != 200 || res.ContentLength != int64(len(data)) {
		t.Fatalf("mounted blob: %d %d", res.StatusCode, res.ContentLength)
	}
	// Blobs aren't visible from images that don't have them.
	if res, _ := e.raw("HEAD", "/v2/bloxblast/game/multi/blobs/"+digest, tok, nil, nil); res.StatusCode != 404 {
		t.Fatalf("unlinked blob: %d", res.StatusCode)
	}
	// A manifest referencing a blob the image lacks is refused.
	man := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` + strings.Repeat("1", 64) + `","size":2},"layers":[]}`
	res, body = e.raw("PUT", "/v2/bloxblast/game/chunks/manifests/x", tok, []byte(man), map[string]string{"Content-Type": "application/vnd.oci.image.manifest.v1+json"})
	if res.StatusCode != 400 || !strings.Contains(string(body), "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("missing blob: %d %s", res.StatusCode, body)
	}
}

type digester interface{ Digest() (v1.Hash, error) }

func mustDigest(t *testing.T, d digester) string {
	t.Helper()
	h, err := d.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func TestRegistryQuotaAndRetention(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	rs := defaultRegistrySettings()
	rs.QuotaMB = 1
	if err := e.srv.saveRegistrySettings(ctx, rs); err != nil {
		t.Fatal(err)
	}
	small, _ := random.Image(100<<10, 2)
	if err := remote.Write(e.ref(t, "bloxblast/game/app:one"), small, basic(tok)); err != nil {
		t.Fatalf("small push: %v", err)
	}
	big, _ := random.Image(600<<10, 2)
	if err := remote.Write(e.ref(t, "bloxblast/game/app:big"), big, basic(tok)); regCode(err) != "DENIED" {
		t.Fatalf("over quota: %v", err)
	}
	// Re-pushing blobs the repository already has doesn't count again.
	if err := remote.Write(e.ref(t, "bloxblast/game/other:one"), small, basic(tok)); err != nil {
		t.Fatalf("same blobs elsewhere in the repo: %v", err)
	}

	// Retention: untag "one", age everything, collect.
	if err := remote.Delete(e.ref(t, "bloxblast/game/app:one"), basic(tok)); err != nil {
		t.Fatal(err)
	}
	var blobsBefore int64
	blobsBefore, _ = e.db.NewSelect().Model((*model.RegistryBlob)(nil)).Count(ctx)
	e.srv.ci.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	// app's manifest is gone; other:one still holds the same blobs.
	if _, err := remote.Image(e.ref(t, "bloxblast/game/app@"+mustDigest(t, small)), basic(tok)); regCode(err) != "MANIFEST_UNKNOWN" && regCode(err) != "NAME_UNKNOWN" {
		t.Fatalf("untagged manifest survived: %v", err)
	}
	if _, err := remote.Image(e.ref(t, "bloxblast/game/other:one"), basic(tok)); err != nil {
		t.Fatalf("tagged image collected: %v", err)
	}
	blobsAfter, _ := e.db.NewSelect().Model((*model.RegistryBlob)(nil)).Count(ctx)
	if blobsAfter == 0 || blobsAfter > blobsBefore {
		t.Fatalf("blobs %d -> %d", blobsBefore, blobsAfter)
	}
	// Deleting the last tag frees the blobs after another pass.
	if err := remote.Delete(e.ref(t, "bloxblast/game/other:one"), basic(tok)); err != nil {
		t.Fatal(err)
	}
	e.srv.ci.now = func() time.Time { return time.Now().Add(20 * 24 * time.Hour) }
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	// Collecting the manifest gave its blob links a fresh day of grace.
	if n, _ := e.db.NewSelect().Model((*model.RegistryBlob)(nil)).Count(ctx); n == 0 {
		t.Fatal("blobs collected together with their manifest")
	}
	e.srv.ci.now = func() time.Time { return time.Now().Add(21*24*time.Hour + time.Hour) }
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.db.NewSelect().Model((*model.RegistryBlob)(nil)).Count(ctx); n != 0 {
		t.Fatalf("%d blobs left after collecting everything", n)
	}
	if n, _ := e.db.NewSelect().Model((*model.RegistryImage)(nil)).Count(ctx); n != 0 {
		t.Fatalf("%d empty images left", n)
	}

	// keep_last_tags.
	e.srv.ci.now = nil
	rs = defaultRegistrySettings()
	rs.KeepLastTags = 2
	_ = e.srv.saveRegistrySettings(ctx, rs)
	for i, tag := range []string{"g1", "g2", "g3", "master"} {
		img, _ := random.Image(64, 1)
		if err := remote.Write(e.ref(t, "bloxblast/game/app:"+tag), img, basic(tok)); err != nil {
			t.Fatal(err)
		}
		_ = i
		time.Sleep(10 * time.Millisecond)
	}
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	tags, _ := remote.List(e.ref(t, "bloxblast/game/app:x").Context(), basic(tok))
	if strings.Join(tags, ",") != "g2,g3,master" {
		t.Fatalf("keep_last_tags: %v", tags)
	}
}

func TestRegistryJobTokens(t *testing.T) {
	e := newRegEnv(t)
	r := e.registerRunner(e.admin, "r1", 2)
	e.commit("main", ".tgp/workflows/ci.yml", "name: CI\non: [push, pull_request]\njobs:\n  test:\n    steps:\n      - run: make test\n", "CI")
	push := r.mustFetch()
	if !push.Trusted || push.Registry.Host != "git.example.com" || push.Registry.Path != "bloxblast/game" {
		t.Fatalf("push job: trusted=%v registry=%+v", push.Trusted, push.Registry)
	}
	trusted := push.Git.Token
	img, _ := random.Image(256, 1)
	if err := remote.Write(e.ref(t, "bloxblast/game/issues:g1"), img, basic(trusted)); err != nil {
		t.Fatalf("trusted job push: %v", err)
	}
	// The pusher is the run's actor, through the job.
	var m model.RegistryManifest
	if err := e.db.NewSelect().Model(&m).Limit(1).Scan(context.Background()); err != nil || m.PushedByJob == nil || *m.PushedByJob != push.ID || m.PushedByID == nil {
		t.Fatalf("pushed by: %+v %v", m, err)
	}
	// Job tokens can't touch other repositories.
	e.admin.mustDo("POST", "/repos", map[string]any{"name": "finance", "auto_init": true}, 201)
	if err := remote.Write(e.ref(t, "bloxblast/finance:x"), img, basic(trusted)); regCode(err) != "NAME_UNKNOWN" {
		t.Fatalf("other repo: %v", err)
	}
	// The API accepts the job token read-only, for its own repository.
	job := e.withToken(trusted)
	job.mustDo("GET", "/repos/game", nil, 200)
	job.mustDo("GET", "/repos/game/runs", nil, 200)
	job.mustDo("GET", "/auth/session", nil, 200)
	if res := job.do("GET", "/repos/finance", nil); res.status != 403 && res.status != 404 {
		t.Fatalf("other repo via API: %d", res.status)
	}
	if res := job.do("GET", "/repos", nil); res.status != 403 {
		t.Fatalf("repo list via API: %d %s", res.status, res.body)
	}
	if res := job.do("POST", "/repos/game/issues", map[string]any{"title": "x"}); res.status != 403 {
		t.Fatalf("write via API: %d", res.status)
	}
	r.complete(push.ID, "success", nil)
	// Once the job is done, the token is dead.
	if _, err := remote.Image(e.ref(t, "bloxblast/game/issues:g1"), basic(trusted)); err == nil {
		t.Fatal("finished job's token still works")
	}
	if res := job.do("GET", "/repos/game", nil); res.status != 401 {
		t.Fatalf("finished job via API: %d", res.status)
	}

	// A pull request run's token can pull but not push.
	e.commit("feature", "x.txt", "x", "Change")
	e.mia.mustDo("POST", "/repos/game/pulls", map[string]any{"title": "Feature", "head": "feature"}, 201)
	var pr *specT
	for i := 0; i < 5 && pr == nil; i++ {
		s := r.fetch()
		if s != nil && strings.HasPrefix(s.Env["GITHUB_EVENT_NAME"], "pull_request") {
			pr = s
		} else if s != nil {
			r.complete(s.ID, "success", nil)
		}
	}
	if pr == nil || pr.Trusted {
		t.Fatalf("pull request job: %+v", pr)
	}
	if _, err := remote.Image(e.ref(t, "bloxblast/game/issues:g1"), basic(pr.Git.Token)); err != nil {
		t.Fatalf("PR job pull: %v", err)
	}
	if err := remote.Write(e.ref(t, "bloxblast/game/issues:pr"), img, basic(pr.Git.Token)); regCode(err) != "DENIED" {
		t.Fatalf("PR job push: %v", err)
	}
}

func TestPackagesAPI(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	img, _ := random.Image(1024, 2)
	if err := remote.Write(e.ref(t, "bloxblast/game/issues:g1"), img, basic(tok)); err != nil {
		t.Fatal(err)
	}
	if err := remote.Tag(e.ref(t, "bloxblast/game/issues:master").(name.Tag), img, basic(tok)); err != nil {
		t.Fatal(err)
	}
	idx, _ := random.Index(256, 1, 2)
	if err := remote.WriteIndex(e.ref(t, "bloxblast/game/issues:multi"), idx, basic(tok)); err != nil {
		t.Fatal(err)
	}

	var list apigen.PackageList
	e.tom.mustDo("GET", "/repos/game/packages", nil, 200).decode(t, &list)
	if list.Registry != "git.example.com" || list.Namespace != "bloxblast" || len(list.Images) != 1 || list.QuotaBytes != 10240<<20 {
		t.Fatalf("list: %+v", list)
	}
	p := list.Images[0]
	if p.Name != "issues" || p.Path != "bloxblast/game/issues" || p.Tags != 3 || p.SizeBytes == 0 || list.UsageBytes < p.SizeBytes || p.LatestTag == nil || *p.LatestTag != "multi" {
		t.Fatalf("package: %+v", p)
	}
	var vs apigen.PackageVersionList
	e.tom.mustDo("GET", "/repos/game/packages/versions?name=issues", nil, 200).decode(t, &vs)
	// The index's two child manifests are folded under it.
	if len(vs.Versions) != 2 {
		t.Fatalf("versions: %+v", vs)
	}
	index, image := vs.Versions[0], vs.Versions[1]
	if index.Kind != apigen.PackageVersionKindIndex || strings.Join(index.Tags, ",") != "multi" || len(index.Platforms) != 0 && index.SizeBytes == 0 {
		t.Fatalf("index version: %+v", index)
	}
	if image.Kind != apigen.PackageVersionKindImage || strings.Join(image.Tags, ",") != "g1,master" || image.PushedBy == nil || image.PushedBy.Username != "mia" {
		t.Fatalf("image version: %+v", image)
	}

	// Testers can't delete; maintainers can.
	e.tom.mustDo("DELETE", "/repos/game/packages/tags?name=issues&tag=master", nil, 403)
	e.mia.mustDo("DELETE", "/repos/game/packages/tags?name=issues&tag=master", nil, 204)
	e.mia.mustDo("DELETE", "/repos/game/packages/tags?name=issues&tag=nope", nil, 404)
	e.mia.mustDo("DELETE", "/repos/game/packages/versions?name=issues&digest="+index.Digest, nil, 204)
	e.mia.mustDo("GET", "/repos/game/packages/versions?name=nope", nil, 404)
	if tags, _ := remote.List(e.ref(t, "bloxblast/game/issues:x").Context(), basic(tok)); strings.Join(tags, ",") != "g1" {
		t.Fatalf("tags after API deletes: %v", tags)
	}

	// Admin settings.
	e.mia.mustDo("GET", "/admin/registry/settings", nil, 403)
	var rs apigen.RegistrySettings
	e.admin.mustDo("PATCH", "/admin/registry/settings", map[string]any{"quota_mb": 500, "keep_last_tags": 10, "keep_last_tags_patterns": []string{"g*", "sha-*"}}, 200).decode(t, &rs)
	if rs.QuotaMb != 500 || rs.KeepLastTags != 10 || rs.UntaggedRetentionDays != 7 || len(rs.KeepLastTagsPatterns) != 2 {
		t.Fatalf("settings: %+v", rs)
	}
	if r := e.admin.do("PATCH", "/admin/registry/settings", map[string]any{"untagged_retention_days": 0}); r.status != 422 && r.status != 400 {
		t.Fatalf("invalid settings: %d %s", r.status, r.body)
	}
}

// regUploadRow loads the upload a Location or Docker-Upload-UUID names.
func (e *regEnv) regUploadRow(t *testing.T, id string) *model.RegistryUpload {
	t.Helper()
	up := new(model.RegistryUpload)
	if err := e.db.NewSelect().Model(up).Where("id = ?", id).Scan(context.Background()); err != nil {
		t.Fatalf("upload %s: %v", id, err)
	}
	return up
}

func TestRegistryUploadLimits(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	e.admin.mustDo("POST", "/repos", map[string]any{"name": "finance", "auto_init": true}, 201)
	rs := defaultRegistrySettings()
	rs.QuotaMB = 1
	if err := e.srv.saveRegistrySettings(ctx, rs); err != nil {
		t.Fatal(err)
	}
	start := func() (string, string) {
		t.Helper()
		res, body := e.raw("POST", "/v2/bloxblast/finance/app/blobs/uploads/", tok, nil, nil)
		if res.StatusCode != 202 {
			t.Fatalf("start: %d %s", res.StatusCode, body)
		}
		return res.Header.Get("Location"), res.Header.Get("Docker-Upload-UUID")
	}
	chunk := bytes.Repeat([]byte("x"), 700<<10)
	gone := func(id string) bool {
		n, err := e.db.NewSelect().Model((*model.RegistryUpload)(nil)).Where("id = ?", id).Count(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n == 0
	}

	locA, idA := start()
	if res, body := e.raw("PATCH", locA, tok, chunk, nil); res.StatusCode != 202 {
		t.Fatalf("first upload: %d %s", res.StatusCode, body)
	}
	// An upload can't hold more than the quota (the blob could never be
	// added); a refused upload is discarded.
	locX, idX := start()
	if res, body := e.raw("PATCH", locX, tok, chunk, nil); res.StatusCode != 202 {
		t.Fatalf("upload within the quota: %d %s", res.StatusCode, body)
	}
	finance, err := e.srv.repos.Get(ctx, e.db, "finance")
	if err != nil {
		t.Fatal(err)
	}
	upX := e.regUploadRow(t, idX)
	partX := uploadPartKey(finance.ID, upX.ID, 0, regPartIDs(upX)[0])
	if !blobExists(t, e.srv, partX) {
		t.Fatalf("part %s not stored", partX)
	}
	if res, body := e.raw("PATCH", locX, tok, chunk, nil); res.StatusCode != 403 || !strings.Contains(string(body), "larger than") {
		t.Fatalf("upload over the quota: %d %s", res.StatusCode, body)
	}
	if !gone(idX) {
		t.Fatal("refused upload kept")
	}
	// Its parts go at once, not after the grace period (they'd hold
	// storage the quota no longer counts).
	if blobExists(t, e.srv, partX) {
		t.Fatal("refused upload's part kept")
	}
	// Uploads in progress together can't hold more than twice the quota.
	locB, _ := start()
	if res, body := e.raw("PATCH", locB, tok, chunk, nil); res.StatusCode != 202 {
		t.Fatalf("second upload: %d %s", res.StatusCode, body)
	}
	locC, idC := start()
	if res, body := e.raw("PATCH", locC, tok, chunk, nil); res.StatusCode != 403 || !strings.Contains(string(body), "twice") {
		t.Fatalf("third upload over twice the quota: %d %s", res.StatusCode, body)
	}
	if !gone(idC) {
		t.Fatal("refused upload kept")
	}
	locD, _ := start()
	if res, body := e.raw("PATCH", locD, tok, chunk[:200<<10], nil); res.StatusCode != 202 {
		t.Fatalf("upload within the limit: %d %s", res.StatusCode, body)
	}

	// At most maxOpenUploads uploads per repository (A, B and D are open).
	for i := 3; i < maxOpenUploads; i++ {
		start()
	}
	res, body := e.raw("POST", "/v2/bloxblast/finance/other/blobs/uploads/", tok, nil, nil)
	if res.StatusCode != 429 || !strings.Contains(string(body), "TOOMANYREQUESTS") {
		t.Fatalf("too many uploads: %d %s", res.StatusCode, body)
	}

	// Deleting the repository deletes its uploads' parts, after the
	// grace period.
	up := e.regUploadRow(t, idA)
	key := uploadPartKey(finance.ID, up.ID, 0, regPartIDs(up)[0])
	rc, err := e.srv.store.Get(ctx, key)
	if err != nil {
		t.Fatalf("part %s: %v", key, err)
	}
	rc.Close()
	e.admin.mustDo("DELETE", "/repos/finance", nil, 204)
	if !blobExists(t, e.srv, key) {
		t.Fatal("part deleted before the grace period")
	}
	purgeAfterGrace(t, e.srv)
	if _, err := e.srv.store.Get(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("part survived the repository: %v", err)
	}
}

func TestRegistryUploadIntegrity(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	res, _ := e.raw("POST", "/v2/bloxblast/game/blobs/blobs/uploads/", tok, nil, nil)
	if res.StatusCode != 202 {
		t.Fatalf("start: %d", res.StatusCode)
	}
	loc, id := res.Header.Get("Location"), res.Header.Get("Docker-Upload-UUID")
	tgt, rerr := e.srv.regResolve(ctx, "bloxblast/game/blobs")
	if rerr != nil {
		t.Fatal(rerr)
	}

	// Two requests appending the same part: the loser must neither
	// overwrite nor delete the winner's chunk.
	up1, up2 := e.regUploadRow(t, id), e.regUploadRow(t, id)
	good := []byte("the-real-content")
	patch := func(up *model.RegistryUpload, b []byte) *regErr {
		return e.srv.regAppend(httptest.NewRequest("PATCH", loc, bytes.NewReader(b)), tgt, up)
	}
	if rerr := patch(up1, good); rerr != nil {
		t.Fatalf("winner: %v", rerr)
	}
	if rerr := patch(up2, []byte("a-forged-content")); rerr == nil || rerr.Status != 409 {
		t.Fatalf("loser: %v", rerr)
	}
	up := e.regUploadRow(t, id)
	key := uploadPartKey(tgt.repo.ID, id, 0, regPartIDs(up)[0])
	rc, err := e.srv.store.Get(ctx, key)
	if err != nil {
		t.Fatalf("winner's chunk: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, good) {
		t.Fatalf("winner's chunk is %q", got)
	}

	// Stored parts that don't match the recorded hash never become the
	// blob: the parts are hashed again while they're copied.
	if err := e.srv.store.Put(ctx, key, strings.NewReader("tampered-content"), 16); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(good)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	res, body := e.raw("PUT", loc+"?digest="+digest, tok, nil, nil)
	if res.StatusCode != 400 || !strings.Contains(string(body), "DIGEST_INVALID") {
		t.Fatalf("tampered upload: %d %s", res.StatusCode, body)
	}
	if n, _ := e.db.NewSelect().Model((*model.RegistryBlob)(nil)).Where("digest = ?", digest).Count(ctx); n != 0 {
		t.Fatal("tampered blob recorded")
	}
	if copies := e.regBlobCopies(t, digest); len(copies) != 0 {
		t.Fatalf("tampered blob stored: %v", copies)
	}
	if n, _ := e.db.NewSelect().Model((*model.RegistryUpload)(nil)).Where("id = ?", id).Count(ctx); n != 0 {
		t.Fatal("tampered upload kept")
	}
}

func TestRegistryRepushAfterDelete(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	img, _ := random.Image(1024, 2)
	ref := e.ref(t, "bloxblast/game/app:v1")
	if err := remote.Write(ref, img, basic(tok)); err != nil {
		t.Fatal(err)
	}
	// Days later the image is deleted and pushed again. The client sees
	// the layers are still there and skips them, so the garbage collector
	// must leave them until the manifest arrives.
	e.srv.ci.now = func() time.Time { return time.Now().Add(3 * 24 * time.Hour) }
	if err := remote.Delete(e.ref(t, "bloxblast/game/app@"+mustDigest(t, img)), basic(tok)); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	layers, _ := img.Layers()
	for _, l := range layers {
		d, _ := l.Digest()
		if res, _ := e.raw("HEAD", "/v2/bloxblast/game/app/blobs/"+d.String(), tok, nil, nil); res.StatusCode != 200 {
			t.Fatalf("layer %s collected right after the delete: %d", d, res.StatusCode)
		}
	}
	if err := remote.Write(ref, img, basic(tok)); err != nil {
		t.Fatalf("re-push: %v", err)
	}

	// A manifest needs its blobs stored, not just linked.
	d, _ := layers[0].Digest()
	if _, err := e.db.NewDelete().Model((*model.RegistryBlob)(nil)).Where("digest = ?", d.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	raw, _ := img.RawManifest()
	mt, _ := img.MediaType()
	res, body := e.raw("PUT", "/v2/bloxblast/game/app/manifests/v2", tok, raw, map[string]string{"Content-Type": string(mt)})
	if res.StatusCode != 400 || !strings.Contains(string(body), "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("manifest with an unstored blob: %d %s", res.StatusCode, body)
	}
}

// regPushBlob uploads b in one request (POST ?digest=) and returns its
// digest.
func (e *regEnv) regPushBlob(t *testing.T, image, tok string, b []byte) string {
	t.Helper()
	sum := sha256.Sum256(b)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	res, body := e.raw("POST", "/v2/"+image+"/blobs/uploads/?digest="+digest, tok, b, nil)
	if res.StatusCode != 201 {
		t.Fatalf("push blob: %d %s", res.StatusCode, body)
	}
	return digest
}

// regBlobCopies lists the stored copies of a blob (local storage).
func (e *regEnv) regBlobCopies(t *testing.T, digest string) []string {
	t.Helper()
	root := e.srv.store.(*storage.Local).Root
	m, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(blobStorageKey(digest, ""))+"*"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range m {
		rel, _ := filepath.Rel(root, m[i])
		m[i] = filepath.ToSlash(rel)
	}
	return m
}

// The garbage collector deletes an orphan blob's row and queues its
// stored copy for deletion. An upload of the same blob afterwards stores
// it again; deleting the queued copy must not touch that one.
func TestRegistryGCStoreRace(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	content := []byte("a layer pushed, deleted and pushed again")
	digest := e.regPushBlob(t, "bloxblast/game/app", tok, content)
	if res, body := e.raw("DELETE", "/v2/bloxblast/game/app/blobs/"+digest, tok, nil, nil); res.StatusCode != 202 {
		t.Fatalf("unlink: %d %s", res.StatusCode, body)
	}
	e.srv.ci.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	var oldKey string
	e.srv.reg.testHook = func(event, d, key string) {
		if event != "gc-blob-unrecorded" || d != digest {
			return
		}
		oldKey = key
		e.regPushBlob(t, "bloxblast/game/app", tok, content)
	}
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	e.srv.reg.testHook = nil
	if oldKey == "" {
		t.Fatal("the collector didn't collect the orphan blob")
	}
	res, body := e.raw("GET", "/v2/bloxblast/game/app/blobs/"+digest, tok, nil, nil)
	if res.StatusCode != 200 || !bytes.Equal(body, content) {
		t.Fatalf("blob stored again during collection: %d %q", res.StatusCode, body)
	}
	b := new(model.RegistryBlob)
	if err := e.db.NewSelect().Model(b).Where("digest = ?", digest).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if blobStorageKey(digest, b.Gen) == oldKey {
		t.Fatalf("the blob was stored again under the collected key %s", oldKey)
	}
	if copies := e.regBlobCopies(t, digest); len(copies) != 2 {
		t.Fatalf("stored copies before the grace period: %v", copies)
	}
	purgeAfterGrace(t, e.srv)
	if copies := e.regBlobCopies(t, digest); len(copies) != 1 || copies[0] != blobStorageKey(digest, b.Gen) || copies[0] == oldKey {
		t.Fatalf("stored copies %v, recorded %s, collected %s", copies, blobStorageKey(digest, b.Gen), oldKey)
	}
	if res, body := e.raw("GET", "/v2/bloxblast/game/app/blobs/"+digest, tok, nil, nil); res.StatusCode != 200 || !bytes.Equal(body, content) {
		t.Fatalf("blob after the purge: %d %q", res.StatusCode, body)
	}
}

// Two uploads of the same new blob: the one whose row loses deletes its
// own copy, never the recorded one.
func TestRegistryConcurrentBlobStore(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	content := []byte("two pushes of one layer at once")
	var keys []string
	e.srv.reg.testHook = func(event, d, key string) {
		if event != "blob-stored" {
			return
		}
		keys = append(keys, key)
		if len(keys) == 1 {
			// The other upload stores and records its copy first.
			e.regPushBlob(t, "bloxblast/game/other", tok, content)
		}
	}
	digest := e.regPushBlob(t, "bloxblast/game/app", tok, content)
	e.srv.reg.testHook = nil
	if len(keys) != 2 || keys[0] == keys[1] {
		t.Fatalf("copies stored: %v", keys)
	}
	b := new(model.RegistryBlob)
	if err := e.db.NewSelect().Model(b).Where("digest = ?", digest).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if got := blobStorageKey(digest, b.Gen); got != keys[1] {
		t.Fatalf("recorded %s, want the first recorded copy %s", got, keys[1])
	}
	if copies := e.regBlobCopies(t, digest); len(copies) != 1 || copies[0] != keys[1] {
		t.Fatalf("stored copies %v, want only %s", copies, keys[1])
	}
	for _, img := range []string{"app", "other"} {
		res, body := e.raw("GET", "/v2/bloxblast/game/"+img+"/blobs/"+digest, tok, nil, nil)
		if res.StatusCode != 200 || !bytes.Equal(body, content) {
			t.Fatalf("pull from %s: %d %q", img, res.StatusCode, body)
		}
	}
}

// Uploads idle for uploadIdleTimeout are discarded when another upload to
// the repository starts; requests in progress keep theirs active.
func TestRegistryIdleUploads(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	rs := defaultRegistrySettings()
	rs.QuotaMB = 1
	if err := e.srv.saveRegistrySettings(ctx, rs); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Truncate(time.Microsecond) // what the database keeps
	at := func(d time.Duration) { e.srv.ci.now = func() time.Time { return t0.Add(d) } }
	start := func() (string, string) {
		t.Helper()
		res, body := e.raw("POST", "/v2/bloxblast/game/app/blobs/uploads/", tok, nil, nil)
		if res.StatusCode != 202 {
			t.Fatalf("start: %d %s", res.StatusCode, body)
		}
		return res.Header.Get("Location"), res.Header.Get("Docker-Upload-UUID")
	}
	chunk := bytes.Repeat([]byte("x"), 800<<10)
	tgt, rerr := e.srv.regResolve(ctx, "bloxblast/game/app")
	if rerr != nil {
		t.Fatal(rerr)
	}

	at(0)
	locA, idA := start()
	if res, body := e.raw("PATCH", locA, tok, chunk, nil); res.StatusCode != 202 {
		t.Fatalf("A: %d %s", res.StatusCode, body)
	}
	partA := uploadPartKey(tgt.repo.ID, idA, 0, regPartIDs(e.regUploadRow(t, idA))[0])
	at(10 * time.Minute)
	locB, idB := start()
	if res, body := e.raw("PATCH", locB, tok, chunk, nil); res.StatusCode != 202 {
		t.Fatalf("B: %d %s", res.StatusCode, body)
	}
	// A and B hold 1600 KiB of the 2 MiB the uploads may hold.
	locC, _ := start()
	if res, body := e.raw("PATCH", locC, tok, chunk, nil); res.StatusCode != 403 {
		t.Fatalf("C while A is active: %d %s", res.StatusCode, body)
	}

	// 16 minutes after A's last chunk it's abandoned; B isn't.
	at(16 * time.Minute)
	locD, _ := start()
	if n, _ := e.db.NewSelect().Model((*model.RegistryUpload)(nil)).Where("id = ?", idA).Count(ctx); n != 0 {
		t.Fatal("idle upload kept")
	}
	// Its parts go at once, not after the grace period, so abandoned
	// uploads can't hold storage past the quota.
	if _, err := e.srv.store.Get(ctx, partA); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("idle upload's part kept: %v", err)
	}
	e.regUploadRow(t, idB)
	if res, body := e.raw("PATCH", locD, tok, chunk, nil); res.StatusCode != 202 {
		t.Fatalf("D after A was discarded: %d %s", res.StatusCode, body)
	}

	// A request working on B keeps it active.
	e.srv.reg.heartbeat = 5 * time.Millisecond
	at(40 * time.Minute)
	stop := e.srv.regHeartbeat(ctx, idB)
	deadline := time.Now().Add(5 * time.Second)
	for e.regUploadRow(t, idB).UpdatedAt.Before(t0.Add(40 * time.Minute)) {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("heartbeat didn't mark the upload active")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	start()
	e.regUploadRow(t, idB)
}

func TestRegistryLinkLockOrder(t *testing.T) {
	if got := sortedUnique([]string{"sha256:b", "sha256:a", "sha256:b", "sha256:c", "sha256:a"}); strings.Join(got, ",") != "sha256:a,sha256:b,sha256:c" {
		t.Fatalf("sortedUnique: %v", got)
	}
	pg := bun.NewDB(&sql.DB{}, pgdialect.New())
	q := regLockLinksQuery(pg, []int64{3, 1}).String()
	if !strings.HasSuffix(q, `ORDER BY "rib"."image_id", "rib"."digest" FOR UPDATE OF rib`) {
		t.Fatalf("lock query: %s", q)
	}
}

// Blobs stored before generations existed are read and collected under
// the key derived from the digest alone. Pushed again before the queued
// deletion runs, the blob gets a generation, so the deletion of the legacy
// key leaves it alone.
func TestRegistryLegacyBlobKey(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	content := []byte("a layer from an older version")
	digest := e.regPushBlob(t, "bloxblast/game/app", tok, content)
	b := new(model.RegistryBlob)
	if err := e.db.NewSelect().Model(b).Where("digest = ?", digest).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	root := e.srv.store.(*storage.Local).Root
	legacy := blobStorageKey(digest, "")
	if err := os.Rename(filepath.Join(root, blobStorageKey(digest, b.Gen)), filepath.Join(root, legacy)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.NewUpdate().Model((*model.RegistryBlob)(nil)).Set("gen = ''").Where("digest = ?", digest).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if res, body := e.raw("GET", "/v2/bloxblast/game/app/blobs/"+digest, tok, nil, nil); res.StatusCode != 200 || !bytes.Equal(body, content) {
		t.Fatalf("legacy blob: %d %q", res.StatusCode, body)
	}
	if res, _ := e.raw("DELETE", "/v2/bloxblast/game/app/blobs/"+digest, tok, nil, nil); res.StatusCode != 202 {
		t.Fatalf("unlink: %d", res.StatusCode)
	}
	e.srv.ci.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.db.NewSelect().Model((*model.RegistryBlob)(nil)).Where("digest = ?", digest).Exists(ctx); err != nil || ok {
		t.Fatalf("legacy blob row not collected: %v %v", ok, err)
	}
	if copies := e.regBlobCopies(t, digest); len(copies) != 1 || copies[0] != legacy {
		t.Fatalf("legacy copy before the grace period: %v", copies)
	}
	e.regPushBlob(t, "bloxblast/game/app", tok, content)
	purgeAfterGrace(t, e.srv)
	if err := e.db.NewSelect().Model(b).Where("digest = ?", digest).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if copies := e.regBlobCopies(t, digest); b.Gen == "" || len(copies) != 1 || copies[0] != blobStorageKey(digest, b.Gen) {
		t.Fatalf("copies after the purge: %v (recorded generation %q)", copies, b.Gen)
	}
	if res, body := e.raw("GET", "/v2/bloxblast/game/app/blobs/"+digest, tok, nil, nil); res.StatusCode != 200 || !bytes.Equal(body, content) {
		t.Fatalf("blob pushed again: %d %q", res.StatusCode, body)
	}
}

// regIndexJSON is an OCI index listing the images, and its digest.
func regIndexJSON(t *testing.T, imgs ...v1.Image) ([]byte, string) {
	t.Helper()
	var ms []string
	for _, img := range imgs {
		raw, err := img.RawManifest()
		if err != nil {
			t.Fatal(err)
		}
		mt, _ := img.MediaType()
		ms = append(ms, fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":"amd64"}}`, mt, mustDigest(t, img), len(raw)))
	}
	b := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(ms, ",") + `]}`)
	sum := sha256.Sum256(b)
	return b, "sha256:" + hex.EncodeToString(sum[:])
}

// regPutIndex pushes an index and returns the response.
func (e *regEnv) regPutIndex(image, ref, tok string, index []byte) (*http.Response, []byte) {
	return e.raw("PUT", "/v2/"+image+"/manifests/"+ref, tok, index, map[string]string{"Content-Type": "application/vnd.oci.image.index.v1+json"})
}

// regPushUntagged pushes img to image and removes its tag.
func (e *regEnv) regPushUntagged(t *testing.T, image, tok string, img v1.Image) {
	t.Helper()
	ref := e.ref(t, image+":tmp")
	if err := remote.Write(ref, img, basic(tok)); err != nil {
		t.Fatal(err)
	}
	if err := remote.Delete(ref, basic(tok)); err != nil {
		t.Fatal(err)
	}
}

// An index push checks its child manifests exist. The garbage collector
// collecting an old untagged child after that check must not leave the
// index published without it: the check is in the push's transaction.
func TestRegistryIndexChildCollectedDuringPush(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	const image = "bloxblast/game/multi"
	child, _ := random.Image(256, 1)
	childDigest := mustDigest(t, child)
	e.regPushUntagged(t, image, tok, child)
	e.srv.ci.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	index, indexDigest := regIndexJSON(t, child)
	collected := false
	e.srv.reg.testHook = func(event, d, key string) {
		if event != "manifest-put" || d != indexDigest || collected {
			return
		}
		collected = true
		if err := e.srv.RunRegistryGC(ctx); err != nil {
			t.Error(err)
		}
	}
	res, body := e.regPutIndex(image, "v1", tok, index)
	e.srv.reg.testHook = nil
	if !collected {
		t.Fatal("the push didn't reach the hook")
	}
	if res, _ := e.raw("HEAD", "/v2/"+image+"/manifests/"+childDigest, tok, nil, nil); res.StatusCode != 404 {
		t.Fatalf("the collector didn't collect the untagged child: %d", res.StatusCode)
	}
	if res.StatusCode != 400 || !strings.Contains(string(body), "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("index pushed without its child: %d %s", res.StatusCode, body)
	}
	if res, _ := e.raw("HEAD", "/v2/"+image+"/manifests/v1", tok, nil, nil); res.StatusCode != 404 {
		t.Fatalf("index tag published without its child: %d", res.StatusCode)
	}
	// With the child pushed again the index goes through.
	e.regPushUntagged(t, image, tok, child)
	if res, body := e.regPutIndex(image, "v1", tok, index); res.StatusCode != 201 {
		t.Fatalf("index after re-pushing its child: %d %s", res.StatusCode, body)
	}
	if _, err := remote.Image(e.ref(t, image+"@"+childDigest), basic(tok)); err != nil {
		t.Fatalf("pull child: %v", err)
	}
}

// The garbage collector re-checks, in the deleting transaction, that no
// index lists an untagged manifest it selected.
func TestRegistryIndexPushedDuringGC(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	const image = "bloxblast/game/multi"
	child, _ := random.Image(256, 1)
	childDigest := mustDigest(t, child)
	e.regPushUntagged(t, image, tok, child)
	e.srv.ci.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	index, _ := regIndexJSON(t, child)
	pushed := false
	e.srv.reg.testHook = func(event, d, key string) {
		if event != "gc-manifests-selected" || pushed {
			return
		}
		pushed = true
		if res, body := e.regPutIndex(image, "v1", tok, index); res.StatusCode != 201 {
			t.Errorf("index push during collection: %d %s", res.StatusCode, body)
		}
	}
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	e.srv.reg.testHook = nil
	if !pushed {
		t.Fatal("the collector selected no manifests")
	}
	if _, err := remote.Image(e.ref(t, image+"@"+childDigest), basic(tok)); err != nil {
		t.Fatalf("child listed by an index collected: %v", err)
	}
}

// A manifest an index lists can't be deleted, nor collected, until the
// index is gone.
func TestRegistryIndexChildDelete(t *testing.T) {
	e := newRegEnv(t)
	tok := e.miaToken
	ctx := context.Background()
	const image = "bloxblast/game/multi"
	idx, _ := random.Index(256, 1, 2)
	if err := remote.WriteIndex(e.ref(t, image+":v1"), idx, basic(tok)); err != nil {
		t.Fatal(err)
	}
	im, _ := idx.IndexManifest()
	child := im.Manifests[0].Digest.String()
	res, body := e.raw("DELETE", "/v2/"+image+"/manifests/"+child, tok, nil, nil)
	if res.StatusCode != 409 || !strings.Contains(string(body), "DENIED") {
		t.Fatalf("delete a listed child: %d %s", res.StatusCode, body)
	}
	e.mia.mustDo("DELETE", "/repos/game/packages/versions?name=multi&digest="+child, nil, 409)
	e.srv.ci.now = func() time.Time { return time.Now().Add(30 * 24 * time.Hour) }
	if err := e.srv.RunRegistryGC(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range im.Manifests {
		if res, _ := e.raw("HEAD", "/v2/"+image+"/manifests/"+m.Digest.String(), tok, nil, nil); res.StatusCode != 200 {
			t.Fatalf("child %s of a tagged index: %d", m.Digest, res.StatusCode)
		}
	}
	e.srv.ci.now = nil
	if res, body := e.raw("DELETE", "/v2/"+image+"/manifests/"+mustDigest(t, idx), tok, nil, nil); res.StatusCode != 202 {
		t.Fatalf("delete index: %d %s", res.StatusCode, body)
	}
	if res, body := e.raw("DELETE", "/v2/"+image+"/manifests/"+child, tok, nil, nil); res.StatusCode != 202 {
		t.Fatalf("delete child after its index: %d %s", res.StatusCode, body)
	}
}

func TestRegistryManifestLockQueries(t *testing.T) {
	pg := bun.NewDB(&sql.DB{}, pgdialect.New())
	if q := regLockManifestsQuery(pg, []int64{3, 1}).String(); !strings.HasSuffix(q, `ORDER BY "rm"."id" FOR UPDATE`) {
		t.Fatalf("manifest lock query: %s", q)
	}
	var dest []model.RegistryManifest
	if q := regChildManifestsQuery(pg, true, &dest, 1, []string{"sha256:a"}).String(); !strings.HasSuffix(q, `ORDER BY "rm"."id" FOR SHARE`) {
		t.Fatalf("child lock query: %s", q)
	}
	if q := regChildManifestsQuery(pg, false, &dest, 1, []string{"sha256:a"}).String(); strings.Contains(q, " FOR ") {
		t.Fatalf("child query without locks: %s", q)
	}
	// GC locks unused links in the order pushes lock links in.
	if q := regLockUnusedLinksQuery(pg, time.Now()).String(); !strings.HasSuffix(q, `ORDER BY "rib"."image_id", "rib"."digest" FOR UPDATE OF rib`) ||
		!strings.Contains(q, "NOT EXISTS") {
		t.Fatalf("unused link lock query: %s", q)
	}
	if q := regLockLinksQuery(pg, []int64{1}).String(); !strings.HasSuffix(q, `ORDER BY "rib"."image_id", "rib"."digest" FOR UPDATE OF rib`) {
		t.Fatalf("push link lock query: %s", q)
	}
}
