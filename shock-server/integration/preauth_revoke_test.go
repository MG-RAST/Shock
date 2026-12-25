package integration_test

// A preauth grants only what its creator can still read at delivery, and only
// until ValidTill.

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"path"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// pavDo sends a request (no Authorization header when auth is "") and returns
// status and body.
func pavDo(t *testing.T, method, pathOrURL, auth string, body io.Reader, ctype string) (int, []byte) {
	t.Helper()
	if len(pathOrURL) > 0 && pathOrURL[0] == '/' {
		pathOrURL = serverURL + pathOrURL
	}
	req, err := http.NewRequest(method, pathOrURL, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, pathOrURL, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	return resp.StatusCode, b
}

// pavErrors decodes the error list of a standard response.
func pavErrors(t *testing.T, b []byte) []string {
	t.Helper()
	var sr standardResponse
	if err := json.Unmarshal(b, &sr); err != nil {
		t.Fatalf("decoding %.300s: %v", b, err)
	}
	return sr.Error
}

func pavTag(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "pav" + hex.EncodeToString(b)
}

// pavCreate POSTs a multipart node with the given fields (and an optional
// upload) as auth, registers its deletion and returns its id.
func pavCreate(t *testing.T, auth string, fields map[string]string, content []byte) string {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		w.WriteField(k, v)
	}
	if content != nil {
		part, err := w.CreateFormFile("upload", "pav.txt")
		if err != nil {
			t.Fatal(err)
		}
		part.Write(content)
	}
	w.Close()
	status, b := pavDo(t, "POST", "/node", auth, &buf, w.FormDataContentType())
	if status != http.StatusOK {
		t.Fatalf("creating node: status %d body %.300s", status, b)
	}
	var sr standardResponse
	var nd nodeData
	if err := json.Unmarshal(b, &sr); err != nil || json.Unmarshal(sr.Data, &nd) != nil || nd.Id == "" {
		t.Fatalf("decoding node from %.300s", b)
	}
	cleanupNode(t, adminAuth, nd.Id)
	return nd.Id
}

// pavVirtual creates a virtual node over sources as auth.
func pavVirtual(t *testing.T, auth string, sources string, tag string) string {
	t.Helper()
	fields := map[string]string{"type": "virtual", "source": sources}
	if tag != "" {
		fields["attributes_str"] = `{"pavtag":"` + tag + `"}`
	}
	return pavCreate(t, auth, fields, nil)
}

// pavACL changes an ACL of node id as auth, e.g. ("PUT", "read", id, user1UUID)
// or ("DELETE", "public_read", id, "").
func pavACL(t *testing.T, auth, method, kind, id, users string) {
	t.Helper()
	p := "/node/" + id + "/acl/" + kind
	if users != "" {
		p += "?users=" + users
	}
	if status, b := pavDo(t, method, p, auth, nil, ""); status != http.StatusOK {
		t.Fatalf("%s %s: status %d body %.300s", method, p, status, b)
	}
}

// pavPreauth requests a download_url as auth and returns url and preauth id.
func pavPreauth(t *testing.T, auth, p string) (string, string) {
	t.Helper()
	status, b := pavDo(t, "GET", p, auth, nil, "")
	if status != http.StatusOK {
		t.Fatalf("GET %s: status %d body %.300s", p, status, b)
	}
	var sr standardResponse
	var pd preAuthResponseData
	if err := json.Unmarshal(b, &sr); err != nil || json.Unmarshal(sr.Data, &pd) != nil || pd.Url == "" {
		t.Fatalf("decoding preauth from %.300s", b)
	}
	pid := path.Base(pd.Url)
	t.Cleanup(func() { preauth.Delete(pid) })
	return pd.Url, pid
}

// pavStored returns the stored preauth record, or nil if there is none.
func pavStored(t *testing.T, pid string) *preauth.PreAuth {
	t.Helper()
	p, err := preauth.Load(pid)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("preauth.Load(%s): %v", pid, err)
	}
	return p
}

// pavWrite stores a preauth record directly (as an old server or another
// creator would have) and returns its url.
func pavWrite(t *testing.T, nodes []string, creator string) (string, string) {
	t.Helper()
	pid := pavTag(t)
	if _, err := preauth.New(pid, "download", nodes, map[string]string{"filename": "pav.txt"}, creator, "", ""); err != nil {
		t.Fatalf("preauth.New: %v", err)
	}
	t.Cleanup(func() { preauth.Delete(pid) })
	return serverURL + "/preauth/" + pid, pid
}

// pavAssertRefused checks that fetching u gives 401 with a generic message
// (no creator or node id) and leaves the preauth.
func pavAssertRefused(t *testing.T, u, pid string) {
	t.Helper()
	status, b := pavDo(t, "GET", u, "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
	assert.Equal(t, []string{"User Unauthorized"}, pavErrors(t, b))
	assert.NotNil(t, pavStored(t, pid), "a refused preauth must not be consumed")
}

// pavAssertDelivers checks that fetching u returns content once.
func pavAssertDelivers(t *testing.T, u, pid string, content []byte) {
	t.Helper()
	status, b := pavDo(t, "GET", u, "", nil, "")
	if assert.Equal(t, http.StatusOK, status, "body %.300s", b) {
		assert.Equal(t, content, b)
	}
	assert.Nil(t, pavStored(t, pid), "a delivered preauth is consumed")
}

// user1 creates a preauth on user2's node; user2 revokes and restores user1's read right.
func TestPavPreauthCreatorRevoked(t *testing.T) {
	content := []byte("pav revoked content\n")
	id := pavCreate(t, user2Auth, nil, content)
	pavACL(t, user2Auth, "PUT", "read", id, user1UUID)

	u, pid := pavPreauth(t, user1Auth, "/node/"+id+"?download_url")
	if p := pavStored(t, pid); assert.NotNil(t, p) {
		assert.Equal(t, user1UUID, p.Creator)
	}

	pavACL(t, user2Auth, "DELETE", "read", id, user1UUID)
	pavAssertRefused(t, u, pid)
	pavAssertRefused(t, u, pid)

	pavACL(t, user2Auth, "PUT", "read", id, user1UUID)
	pavAssertDelivers(t, u, pid, content)
}

// The id-list form (POST /node download_url) stores the creator as well.
func TestPavPreauthIDListRevoked(t *testing.T) {
	content := []byte("pav id list content\n")
	id := pavCreate(t, user2Auth, nil, content)
	pavACL(t, user2Auth, "PUT", "read", id, user1UUID)

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("download_url", "1")
	w.WriteField("ids", id)
	w.WriteField("archive_format", "zip")
	w.Close()
	status, b := pavDo(t, "POST", "/node", user1Auth, &buf, w.FormDataContentType())
	if !assert.Equal(t, http.StatusOK, status, "body %.300s", b) {
		return
	}
	var sr standardResponse
	var pd preAuthResponseData
	assert.NoError(t, json.Unmarshal(b, &sr))
	assert.NoError(t, json.Unmarshal(sr.Data, &pd))
	pid := path.Base(pd.Url)
	t.Cleanup(func() { preauth.Delete(pid) })
	if p := pavStored(t, pid); assert.NotNil(t, p) {
		assert.Equal(t, user1UUID, p.Creator)
	}
	pavACL(t, user2Auth, "DELETE", "read", id, user1UUID)
	pavAssertRefused(t, pd.Url, pid)
}

func TestPavPreauthExpired(t *testing.T) {
	content := []byte("pav expired content\n")
	id := pavCreate(t, user1Auth, nil, content)
	u, pid := pavPreauth(t, user1Auth, "/node/"+id+"?download_url")

	// age the record instead of waiting a month
	ctx, cancel := db.Ctx()
	defer cancel()
	res, err := db.Collection("PreAuth").UpdateOne(ctx, db.M{"id": pid}, db.M{"$set": db.M{"validtill": time.Now().Add(-time.Minute)}})
	if !assert.NoError(t, err) || !assert.Equal(t, int64(1), res.ModifiedCount) {
		return
	}
	status, b := pavDo(t, "GET", u, "", nil, "")
	assert.Equal(t, http.StatusNotFound, status, "body %.300s", b)
	assert.Equal(t, []string{"preauth not found"}, pavErrors(t, b))
	assert.Nil(t, pavStored(t, pid), "an expired preauth is removed")
	status, _ = pavDo(t, "GET", u, "", nil, "")
	assert.Equal(t, http.StatusNotFound, status)
}

// A virtual node's preauth needs the creator to still read every source.
func TestPavPreauthVirtualSourceRevoked(t *testing.T) {
	content := []byte("pav virtual source\n")
	src := pavCreate(t, user2Auth, nil, content)
	pavACL(t, user2Auth, "PUT", "read", src, user1UUID)
	tag := pavTag(t)
	v := pavVirtual(t, user1Auth, src, tag) // owned by user1

	u, pid := pavPreauth(t, user1Auth, "/node/"+v+"?download_url")
	qu, qpid := pavPreauth(t, user1Auth, "/node?query&pavtag="+tag+"&download_url")

	pavACL(t, user2Auth, "DELETE", "read", src, user1UUID)
	pavAssertRefused(t, u, pid)
	pavAssertRefused(t, qu, qpid)
	// and no new query-based preauth is handed out: the node is left out
	status, b := pavDo(t, "GET", "/node?query&pavtag="+tag+"&download_url", user1Auth, nil, "")
	assert.Equal(t, http.StatusBadRequest, status, "body %.300s", b)
	assert.Equal(t, []string{"err@node_ReadMany: (download_url) no available files found"}, pavErrors(t, b))

	pavACL(t, user2Auth, "PUT", "read", src, user1UUID)
	pavAssertDelivers(t, u, pid, content)
	status, b = pavDo(t, "GET", qu, "", nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)
}

// A query download_url leaves out a matched virtual node with an unreadable
// source, as it leaves out nodes without a file, and keeps the others.
func TestPavPreauthQuerySkipsUnreadableVirtual(t *testing.T) {
	content := []byte("pav query mixed\n")
	tag := pavTag(t)
	plain := pavCreate(t, user1Auth, map[string]string{"attributes_str": `{"pavtag":"` + tag + `"}`}, content)
	src := pavCreate(t, user2Auth, nil, []byte("pav user2 source\n"))
	pavACL(t, user2Auth, "PUT", "read", src, user1UUID)
	pavVirtual(t, user1Auth, src, tag)
	pavACL(t, user2Auth, "DELETE", "read", src, user1UUID)

	_, pid := pavPreauth(t, user1Auth, "/node?query&pavtag="+tag+"&download_url")
	if p := pavStored(t, pid); assert.NotNil(t, p) {
		assert.Equal(t, []string{plain}, p.Nodes)
	}
}

// Sources of a virtual source are checked too: V2 over V1 over S. The API
// cannot build V2 (and nested virtual nodes cannot be read: MultiReaderAt
// needs Stat), so V2 is written to the database directly; the checks must
// refuse it before any read is attempted.
func TestPavPreauthNestedVirtualSourceRevoked(t *testing.T) {
	src := pavCreate(t, user2Auth, nil, []byte("pav nested source\n"))
	pavACL(t, user2Auth, "PUT", "read", src, user1UUID)
	v1 := pavVirtual(t, user1Auth, src, "")
	v2 := pavVirtual(t, user1Auth, src, "")
	ctx, cancel := db.Ctx()
	defer cancel()
	res, err := db.Collection("Nodes").UpdateOne(ctx, db.M{"id": v2}, db.M{"$set": db.M{"file.virtual_parts": []string{v1}}})
	if !assert.NoError(t, err) || !assert.Equal(t, int64(1), res.ModifiedCount) {
		return
	}
	u, pid := pavPreauth(t, user1Auth, "/node/"+v2+"?download_url")

	pavACL(t, user2Auth, "DELETE", "read", src, user1UUID)
	pavAssertRefused(t, u, pid)
	status, b := pavDo(t, "GET", "/node/"+v2+"?download", user1Auth, nil, "")
	assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
	assert.Equal(t, []string{"User Unauthorized"}, pavErrors(t, b))
}

// A virtual node cannot be built over a public-read virtual node whose source
// the caller may not read.
func TestPavCreateOverPublicVirtualWithPrivateSource(t *testing.T) {
	src := pavCreate(t, user1Auth, nil, []byte("pav private nested\n"))
	v1 := pavVirtual(t, user1Auth, src, "")
	pavACL(t, user1Auth, "PUT", "public_read", v1, "")

	for _, auth := range []string{user2Auth, ""} {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		w.WriteField("type", "virtual")
		w.WriteField("source", v1)
		w.Close()
		status, b := pavDo(t, "POST", "/node", auth, &buf, w.FormDataContentType())
		if status == http.StatusOK {
			var sr standardResponse
			var nd nodeData
			if json.Unmarshal(b, &sr) == nil && json.Unmarshal(sr.Data, &nd) == nil && nd.Id != "" {
				cleanupNode(t, adminAuth, nd.Id)
			}
		}
		assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
	}
}

// An anonymous creator's preauth works only while the node is public-read.
func TestPavPreauthAnonymousCreator(t *testing.T) {
	content := []byte("pav public content\n")
	id := pavCreate(t, user1Auth, nil, content)
	pavACL(t, user1Auth, "PUT", "public_read", id, "")

	u, pid := pavPreauth(t, "", "/node/"+id+"?download_url")
	if p := pavStored(t, pid); assert.NotNil(t, p) {
		assert.Equal(t, "public", p.Creator)
	}

	pavACL(t, user1Auth, "DELETE", "public_read", id, "")
	pavAssertRefused(t, u, pid)

	pavACL(t, user1Auth, "PUT", "public_read", id, "")
	pavAssertDelivers(t, u, pid, content)
}

// Query-based download_url by an anonymous user: no panic, creator "public",
// and a public virtual node over a private source is refused.
func TestPavPreauthQueryAnonymous(t *testing.T) {
	content := []byte("pav anonymous query\n")
	tag := pavTag(t)
	id := pavCreate(t, user1Auth, map[string]string{"attributes_str": `{"pavtag":"` + tag + `"}`}, content)
	pavACL(t, user1Auth, "PUT", "public_read", id, "")

	u, pid := pavPreauth(t, "", "/node?query&pavtag="+tag+"&download_url")
	if p := pavStored(t, pid); assert.NotNil(t, p) {
		assert.Equal(t, "public", p.Creator)
		assert.Equal(t, []string{id}, p.Nodes)
	}
	status, b := pavDo(t, "GET", u, "", nil, "")
	assert.Equal(t, http.StatusOK, status, "body %.300s", b)

	// user1 may read the private source; anonymous may read only the virtual node
	vtag := pavTag(t)
	src := pavCreate(t, user1Auth, nil, []byte("pav private source\n"))
	v := pavVirtual(t, user1Auth, src, vtag)
	pavACL(t, user1Auth, "PUT", "public_read", v, "")
	status, b = pavDo(t, "GET", "/node?query&pavtag="+vtag+"&download_url", "", nil, "")
	assert.Equal(t, http.StatusBadRequest, status, "body %.300s", b)
	status, b = pavDo(t, "GET", "/node/"+v+"?download_url", "", nil, "")
	assert.Equal(t, http.StatusUnauthorized, status, "body %.300s", b)
}

// Records written before creators were stored: plain nodes until ValidTill,
// virtual nodes never.
func TestPavPreauthWithoutCreator(t *testing.T) {
	content := []byte("pav old record\n")
	id := pavCreate(t, user1Auth, nil, content)
	v := pavVirtual(t, user1Auth, id, "")

	u, pid := pavWrite(t, []string{v}, "")
	pavAssertRefused(t, u, pid)

	u, pid = pavWrite(t, []string{id}, "")
	pavAssertDelivers(t, u, pid, content)
}

// A creator that no longer exists gets nothing; an admin creator keeps admin rights.
func TestPavPreauthCreatorUnknownOrAdmin(t *testing.T) {
	content := []byte("pav admin content\n")
	id := pavCreate(t, user1Auth, nil, content)

	u, pid := pavWrite(t, []string{id}, "00000000-0000-0000-0000-00000000dead")
	pavAssertRefused(t, u, pid)

	// a user without rights on the node
	u, pid = pavWrite(t, []string{id}, user2UUID)
	pavAssertRefused(t, u, pid)

	adminUUID, err := user.LookupUuid("test_admin")
	if !assert.NoError(t, err) {
		return
	}
	u, pid = pavWrite(t, []string{id}, adminUUID)
	pavAssertDelivers(t, u, pid, content)
}
