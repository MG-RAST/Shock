package request

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/ioutil"
	"math/rand"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/auth/apikey"
	"github.com/MG-RAST/Shock/shock-server/auth/service"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
	"github.com/jlaffaye/ftp"
)

type checkSumCom struct {
	buf      []byte
	n        int
	checksum string
}

func Log(req *http.Request) {
	host, _, _ := net.SplitHostPort(req.RemoteAddr)
	// failed attempt to get the host in ipv4
	//addrs, _ := net.LookupIP(host)
	//fmt.Println(addrs)
	suffix := ""
	if _, auth := req.Header["Authorization"]; auth {
		suffix += " AUTH"
	}

	if l, has := req.Header["Content-Length"]; has {
		suffix += " Content-Length: " + l[0]
	}
	url := fmt.Sprintf("%s %s", req.Method, LogURI(req))
	logger.Infof("%s \"%s%s\"", host, url, suffix)
}

// Authenticate _
func Authenticate(req *http.Request) (u *user.User, err error) {
	if _, ok := req.Header["Authorization"]; !ok {
		err = errors.New(e.NoAuth)
		return
	}
	header := req.Header.Get("Authorization")
	if u, err = auth.Authenticate(header); err != nil {
		return
	}
	if u.ServiceKey != "" {
		// on every request, since the login itself may come from the cache
		if err = service.Used(u.ServiceKey, clientAddr(req)); err != nil {
			return nil, err
		}
	}
	if u.APIKey != "" {
		apikey.Used(u.APIKey, clientAddr(req))
		if u.ReadOnly && req.Method != http.MethodGet && req.Method != http.MethodHead {
			return nil, e.ErrReadOnlyKey
		}
	}
	return
}

// clientAddr returns the address a request comes from: the peer's or, if that
// is one of [Auth] trusted_proxies, the one the proxy put last in
// X-Forwarded-For. It returns the zero Addr if there is none, which no
// address restriction admits.
func clientAddr(req *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	addr := peer.Addr().Unmap().WithZone("")
	if !service.TrustedProxy(addr) {
		return addr
	}
	fwd := req.Header.Values("X-Forwarded-For")
	if len(fwd) == 0 {
		return addr // a client on the proxy's own machine
	}
	last := fwd[len(fwd)-1]
	addr, err = netip.ParseAddr(strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:]))
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap().WithZone("")
}

// AuthRetryAfter is the Retry-After value (seconds) sent with a 503 when
// the credential could not be checked.
const AuthRetryAfter = "30"

// AuthError answers a failed authentication: 503 with Retry-After when the
// credential could not be checked, 401 for rejected credentials, 400 for a
// header no auth method recognises. With [Other] debug_auth the body
// carries the detailed error; the status is the same.
func AuthError(err error, w http.ResponseWriter, r *http.Request) error {
	status, msg := 0, "Invalid authorization header or content"
	switch {
	case errors.Is(err, auth.ErrUnavailable):
		w.Header().Set("Retry-After", AuthRetryAfter)
		status, msg = http.StatusServiceUnavailable, e.AuthUnavailable
	case errors.Is(err, e.ErrReadOnlyKey):
		status, msg = http.StatusForbidden, err.Error()
	// well-formed header with unknown username or wrong password
	case errors.Is(err, auth.ErrInvalidCredentials) || err.Error() == e.InvalidCredentials:
		status = http.StatusUnauthorized
	case err.Error() == e.InvalidAuth || conf.DEBUG_AUTH:
		status = http.StatusBadRequest
	}
	if status != 0 {
		if conf.DEBUG_AUTH {
			msg = err.Error()
		}
		return responder.RespondWithError(w, r, status, msg)
	}
	err_msg := "Error at Auth: " + err.Error()
	logger.Error(err_msg)
	return responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
}

// DataUpload helper function to create a node from an http data post (not multi-part)
func DataUpload(r *http.Request) (params map[string]string, files file.FormFiles, err error) {
	params = make(map[string]string)
	files = make(file.FormFiles)
	tmpPath := fmt.Sprintf("%s/temp/%d%d", conf.PATH_DATA, rand.Int(), rand.Int())

	// tmpPath, err := ioutil.TempFile(conf.PATH_CACHE+"/temp/", "")
	// if err != nil {
	// 	log.Fatalf("(DataUpload)  cannot create temporary file: %s [Err: %s]", tmpPath, err.Error())
	// 	return
	// }

	files["upload"] = file.FormFile{Name: "filename", Path: tmpPath, Checksum: make(map[string]string)}
	if tmpFile, err := os.OpenFile(tmpPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600); err == nil {
		defer tmpFile.Close()
		hasher := file.NewHasher()
		dst := io.MultiWriter(tmpFile, hasher)
		if _, err = newUploadBudget().copy(dst, r.Body); err != nil {
			// the caller gets no files to remove
			os.Remove(tmpPath)
			return nil, nil, err
		}
		hasher.SetChecksums(files["upload"].Checksum)
	} else {
		return nil, nil, err
	}

	return
}

// ErrUploadTooLarge is returned by DataUpload and ParseMultipartForm when
// the files of a request have more than [Runtime] max_upload_bytes.
var ErrUploadTooLarge = errors.New("the upload is larger than the limit of this server ([Runtime] max_upload_bytes)")

// UploadErrorStatus returns 413 for ErrUploadTooLarge and status otherwise.
func UploadErrorStatus(err error, status int) int {
	if errors.Is(err, ErrUploadTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return status
}

// uploadBudget is what one request may still store as files: [Runtime]
// max_upload_bytes for all its files together (0: no limit).
type uploadBudget struct {
	limited bool
	left    int64
}

func newUploadBudget() *uploadBudget {
	return &uploadBudget{limited: conf.MAX_UPLOAD_BYTES > 0, left: int64(conf.MAX_UPLOAD_BYTES)}
}

// copy copies src to dst like io.Copy and fails with ErrUploadTooLarge when
// src has more bytes than the budget has left. src is the data as it will be
// stored, so a compressed upload is counted after decompression.
func (b *uploadBudget) copy(dst io.Writer, src io.Reader) (int64, error) {
	if !b.limited {
		return io.Copy(dst, src)
	}
	n, err := io.Copy(dst, io.LimitReader(src, b.left+1))
	b.left -= n
	if err == nil && b.left < 0 {
		err = ErrUploadTooLarge
	}
	return n, err
}

// MaxFormFiles is the most files (file parts and upload_url) one multipart
// request may carry.
const MaxFormFiles = 10000

// addFormFile registers a new temp file under name. A file sent earlier in
// the request under the same name is removed, so none is left that the
// caller does not know of.
func addFormFile(files file.FormFiles, name string, f file.FormFile) error {
	if old, ok := files[name]; ok {
		old.Remove()
	} else if len(files) >= MaxFormFiles {
		os.Remove(f.Path)
		return fmt.Errorf("more than %d files in one request", MaxFormFiles)
	}
	files[name] = f
	return nil
}

// MaxFormValueBytes is the largest non-file multipart value ParseMultipartForm
// accepts; it matches MongoDB's document size limit (node.DocumentMaxByte).
const MaxFormValueBytes = 16 * 1024 * 1024

// MaxFormValuesTotalBytes is the largest total size of all non-file multipart
// values in one request that ParseMultipartForm accepts.
const MaxFormValuesTotalBytes = 32 * 1024 * 1024

// ParseMultipartForm helper function for create & update
func ParseMultipartForm(r *http.Request) (params map[string]string, files file.FormFiles, err error) {

	params = make(map[string]string)
	files = make(file.FormFiles)
	reader, err := r.MultipartReader()
	if err != nil {
		err = fmt.Errorf("(ParseMultipartForm) MultipartReader returned: %s", err.Error())
		return
	}

	tmpPath := ""
	budget := newUploadBudget()
	// bytes of non-file values read so far
	valuesTotal := 0
	for { // read until EOF
		//logger.Error("ParseMultipartForm forloop")
		var part *multipart.Part
		part, err = reader.NextPart()
		if err != nil {
			//fmt.Printf("(ParseMultipartForm) NextPart returned: %s\n", err.Error())
			//logger.Error("NextPart returned " + err.Error())
			if err == io.EOF {
				err = nil
			} else {
				params = nil
				err = fmt.Errorf("(ParseMultipartForm) reader.NextPart returned: %s", err.Error())
			}

			return
		}
		//fmt.Printf("(ParseMultipartForm) part.FormName(): %s\n", part.FormName())
		//fmt.Printf("(ParseMultipartForm) part.FileName(): %s\n", part.FileName())
		// params don't have a FileName()
		// files must have FormName() of either "upload", "gzip", "bzip2", "attributes", "subset_indices", or an integer
		if part.FileName() == "" {
			if !util.IsValidParamName(part.FormName()) {
				return nil, files, errors.New("invalid param: " + util.Truncate(part.FormName(), 100))
			}
			limit := MaxFormValueBytes
			if remaining := MaxFormValuesTotalBytes - valuesTotal; remaining < limit {
				limit = remaining
			}
			var value []byte
			value, err = io.ReadAll(io.LimitReader(part, int64(limit)+1))
			if err != nil {
				return nil, files, fmt.Errorf("(ParseMultipartForm) reading param %s: %s", part.FormName(), err.Error())
			}
			if len(value) > MaxFormValueBytes {
				return nil, files, fmt.Errorf("param %s is larger than the limit of %d bytes", part.FormName(), MaxFormValueBytes)
			}
			valuesTotal += len(value)
			if valuesTotal > MaxFormValuesTotalBytes {
				return nil, files, fmt.Errorf("params are larger than the total limit of %d bytes", MaxFormValuesTotalBytes)
			}

			formValue := string(value)
			//fmt.Printf("(ParseMultipartForm) part.FormName(): %s\n", part.FormName())
			if part.FormName() == "upload_url" {
				if !conf.UPLOAD_URL {
					return nil, files, errors.New(ErrUploadURLDisabled)
				}
				tempDir := path.Join(conf.PATH_DATA, "temp")
				var tmpFile *os.File
				tmpFile, err = ioutil.TempFile(tempDir, "")
				if err != nil {
					err = fmt.Errorf("(ParseMultipartForm) ioutil.TempFile returned: %s", err.Error())
					return
				}
				tmpPath = tmpFile.Name()
				//tmpPath = fmt.Sprintf("%s/temp/%d%d", conf.PATH_DATA, rand.Int(), rand.Int())
				if err = addFormFile(files, part.FormName(), file.FormFile{Name: "", Path: tmpPath, Checksum: make(map[string]string)}); err != nil {
					tmpFile.Close()
					return nil, files, err
				}
				// download from url
				//var tmpFile *os.File
				// tmpFile, err = os.Create(tmpPath)
				// if err != nil {
				// 	err = fmt.Errorf("(ParseMultipartForm) os.Create returned: %s", err.Error())
				// 	return
				// }

				var tmpform = files[part.FormName()]
				hasher := file.NewHasher()
				dst := io.MultiWriter(tmpFile, hasher)
				var fileName string
				var body io.ReadCloser
				fileName, body, err = fetchFileStream(r.Context(), formValue)
				if err != nil {
					tmpFile.Close()
					return nil, files, errors.New("unable to stream url: " + err.Error())
				}
				_, err = budget.copy(dst, body)
				if cerr := body.Close(); err == nil && cerr != nil {
					err = cerr // e.g. FTP transfer not confirmed complete
				}
				// not deferred: a request may carry many files
				tmpFile.Close()
				if err != nil {
					err = fmt.Errorf("(ParseMultipartForm) url download failed: %w", err)
					return nil, files, err
				}
				tmpform.Name = fileName
				hasher.SetChecksums(tmpform.Checksum)
				files[part.FormName()] = tmpform

			} else {
				// regular form field
				params[part.FormName()] = formValue
			}
		} else {
			// determine file type
			isSubsetFile := false
			if part.FormName() == "subset_indices" {
				isSubsetFile = true
			}
			isPartsFile := false
			if _, er := strconv.Atoi(part.FormName()); er == nil {
				isPartsFile = true
			}

			//if util.IsValidParamName(part.FormName()) {

			//}

			if !isPartsFile && !util.IsValidFileName(part.FormName()) {
				return nil, files, fmt.Errorf("invalid file param (part.FileName()=%s): %s ", util.Truncate(part.FileName(), 100), util.Truncate(part.FormName(), 100))
			}
			// download it
			tempDir := path.Join(conf.PATH_DATA, "temp")
			var tmpFile *os.File
			tmpFile, err = ioutil.TempFile(tempDir, "")
			if err != nil {
				err = fmt.Errorf("(ParseMultipartForm) ioutil.TempFile returned: %s", err.Error())
				return
			}

			tmpPath = tmpFile.Name()
			//tmpPath = fmt.Sprintf("%s/temp/%d%d", conf.PATH_DATA, rand.Int(), rand.Int())
			if err = addFormFile(files, part.FormName(), file.FormFile{Name: part.FileName(), Path: tmpPath, Checksum: make(map[string]string)}); err != nil {
				tmpFile.Close()
				return nil, files, err
			}
			//var tmpFile *os.File
			// tmpFile, err = os.Create(tmpPath)
			// if err != nil {
			// 	err = fmt.Errorf("(ParseMultipartForm) os.Create returned: %s", err.Error())
			// 	return
			// }

			if util.IsValidUploadFile(part.FormName()) || isPartsFile || isSubsetFile {
				// handle upload or parts files
				var tmpform = files[part.FormName()]
				hasher := file.NewHasher()
				dst := io.MultiWriter(tmpFile, hasher)
				ucReader, ucErr := archive.UncompressReader(part.FormName(), part)
				if ucErr != nil {
					tmpFile.Close()
					ucErr = fmt.Errorf("(ParseMultipartForm) archive.UncompressReader returned: %s", ucErr.Error())
					return nil, files, ucErr
				}
				_, err = budget.copy(dst, ucReader)
				// not deferred: a request may carry many files
				tmpFile.Close()
				if err != nil {
					err = fmt.Errorf("(ParseMultipartForm) io.Copy returned: %w", err)
					return nil, files, err
				}
				if archive.IsValidUncompress(part.FormName()) {
					tmpform.Name = util.StripSuffix(part.FileName())
				}
				hasher.SetChecksums(tmpform.Checksum)
				files[part.FormName()] = tmpform
			} else {
				// handle file where md5 not needed
				_, err = budget.copy(tmpFile, part)
				tmpFile.Close()
				if err != nil {
					err = fmt.Errorf("(ParseMultipartForm) io.Copy returned: %w", err)
					return nil, files, err
				}
			}

		}

	}
}

// ErrUploadURLDisabled is returned for an upload_url field when [Uploads] url=false.
const ErrUploadURLDisabled = "upload_url is disabled on this server ([Uploads] url=false)"

// urlClient fetches upload_url sources. It uses a copy of the default
// transport (TLS verification, proxy from environment, dial and handshake
// timeouts), waits at most urlHeaderTimeout for the response headers and has
// no overall timeout, since remote files can be large.
var urlClient = &http.Client{Transport: newURLTransport()}

const urlHeaderTimeout = 2 * time.Minute

func newURLTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = urlHeaderTimeout
	return t
}

// ftpShutTimeout limits the wait for the server's end-of-transfer reply after
// the data connection is closed.
var ftpShutTimeout = time.Minute

func fetchFileStream(ctx context.Context, urlStr string) (f string, r io.ReadCloser, err error) {
	u, perr := url.Parse(urlStr)
	if perr != nil || (u.Scheme == "") || (u.Host == "") || (u.Path == "") {
		return "", nil, errors.New("Not a valid url: " + urlStr)
	}
	pathParts := strings.Split(strings.TrimRight(u.Path, "/"), "/")
	fileName := pathParts[len(pathParts)-1]
	cleanPath := strings.Join(pathParts, "/")

	if (u.Scheme == "http") || (u.Scheme == "https") {
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return "", nil, errors.New("http request: " + err.Error())
		}
		res, err := urlClient.Do(req)
		if err != nil {
			return "", nil, errors.New("http get returned: " + err.Error())
		}
		if res.StatusCode != 200 { //err in fetching data
			resbody, _ := ioutil.ReadAll(io.LimitReader(res.Body, 4096))
			res.Body.Close()
			return "", nil, fmt.Errorf("url=%s, res=%s", u.String(), resbody)
		}
		return fileName, res.Body, err
	} else if u.Scheme == "ftp" {
		if !conf.UPLOAD_FTP {
			return "", nil, errors.New("ftp:// sources are disabled on this server ([Uploads] ftp=false)")
		}
		body, err := fetchFTP(ctx, u, cleanPath)
		if err != nil {
			return "", nil, errors.New("ftp: " + err.Error())
		}
		return fileName, body, nil
	}
	return "", nil, errors.New("unsupported protocol scheme: " + u.Scheme)
}

// fetchFTP retrieves path anonymously in binary mode. The data connection
// always goes to the control-connection host (the PASV address is ignored).
// Cancelling ctx closes the connections, so pending commands and reads of
// the returned body fail.
func fetchFTP(ctx context.Context, u *url.URL, path string) (io.ReadCloser, error) {
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "21")
	}
	c, err := ftp.Dial(addr, ftp.DialWithContext(ctx), ftp.DialWithTimeout(30*time.Second),
		ftp.DialWithShutTimeout(ftpShutTimeout))
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Quit() })
	if err = c.Login("anonymous", "anonymous"); err != nil { // also switches to binary (TYPE I)
		stop()
		c.Quit()
		return nil, err
	}
	resp, err := c.Retr(path)
	stop()
	if err != nil {
		c.Quit()
		return nil, err
	}
	b := &ftpBody{resp: resp, conn: c}
	b.stop = context.AfterFunc(ctx, func() {
		resp.SetDeadline(time.Now())
		c.Quit()
	})
	return b, nil
}

// ftpBody is the data stream of an FTP retrieval. Close reports an error if
// the server did not confirm a complete transfer.
type ftpBody struct {
	resp *ftp.Response
	conn *ftp.ServerConn
	stop func() bool
}

func (b *ftpBody) Read(p []byte) (int, error) { return b.resp.Read(p) }

func (b *ftpBody) Close() error {
	b.stop()
	err := b.resp.Close()
	b.conn.Quit()
	return err
}

func writeChecksum(f func() hash.Hash, c chan checkSumCom) {
	go func() {
		h := f()
		for {
			select {
			case b := <-c:
				if b.n == 0 {
					c <- checkSumCom{checksum: fmt.Sprintf("%x", h.Sum(nil))}
					return
				} else {
					h.Write(b.buf[0:b.n])
				}
			}
		}
	}()
}

// LogURI returns the request URI for the access log. The id of a
// /preauth/{id} request works like a password, so that path is logged as
// /preauth/<redacted> (with the query string, if any).
func LogURI(req *http.Request) string {
	if strings.HasPrefix(req.URL.Path, "/preauth/") {
		uri := "/preauth/<redacted>"
		if req.URL.RawQuery != "" {
			uri += "?" + req.URL.RawQuery
		}
		return util.Truncate(uri, MaxLogURIBytes)
	}
	if req.RequestURI != "" {
		return util.Truncate(req.RequestURI, MaxLogURIBytes)
	}
	return util.Truncate(req.URL.RequestURI(), MaxLogURIBytes)
}

// MaxLogURIBytes is the most of a request URI that goes into a log line.
const MaxLogURIBytes = 2048
