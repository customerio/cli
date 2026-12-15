package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/customerio/cli/internal/client"
)

// The only storage endpoints an import upload may reach. The file goes to the
// bucket the sign response names, and nowhere else, whatever that response says.
const (
	s3UploadOrigin = "https://s3.amazonaws.com"
	gcsUploadHost  = "storage.googleapis.com"
)

// Bucket names as S3 and GCS allow them, which also keeps a bucket from adding
// a path, query or host to the upload URL.
var (
	s3BucketName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	gcsBucketPath = regexp.MustCompile(`^/[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]/$`)
)

// bucketTransport is replaced in tests so the fake buckets can answer for the
// real storage hosts.
var bucketTransport http.RoundTripper

// Bounds what is read back from the storage provider: an S3 PostResponse or an
// error document is well under this.
const maxBucketResponseBytes = 64 * 1024

// signedUpload is a storage POST built from one sign response.
type signedUpload struct {
	provider string            // "s3" or "gcs"
	url      string            // where the file goes
	fields   map[string]string // the signed form fields, sent before the file
}

// bucketUploadError carries what a failed upload may show: the provider's
// <Message> and status code, never the signed fields.
type bucketUploadError struct {
	status  int
	message string
}

func (e *bucketUploadError) Error() string { return e.message }

// parseSignedUpload turns a sign response into the one POST it allows:
// {"s3": {bucket, key, policy, ...}} or {"gcs": {"url", "fields"}}.
func parseSignedUpload(raw json.RawMessage) (*signedUpload, error) {
	var resp struct {
		S3  map[string]string `json:"s3"`
		GCS *struct {
			URL    string            `json:"url"`
			Fields map[string]string `json:"fields"`
		} `json:"gcs"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("the imports sign response is not the expected JSON object")
	}

	switch {
	case resp.S3 != nil && resp.GCS != nil:
		return nil, fmt.Errorf("the imports sign response names both S3 and GCS; refusing to choose")
	case resp.S3 != nil:
		bucket := resp.S3["bucket"]
		if !s3BucketName.MatchString(bucket) {
			return nil, fmt.Errorf("the imports sign response names no valid S3 bucket; refusing to upload")
		}
		delete(resp.S3, "bucket")
		return &signedUpload{provider: "s3", url: s3UploadOrigin + "/" + bucket, fields: resp.S3}, nil
	case resp.GCS != nil:
		u, err := url.Parse(resp.GCS.URL)
		if err != nil || u.Scheme != "https" || u.Host != gcsUploadHost || u.User != nil ||
			u.RawQuery != "" || u.Fragment != "" || !gcsBucketPath.MatchString(u.Path) {
			return nil, fmt.Errorf("the imports sign response names a GCS upload URL outside https://%s/<bucket>/; refusing to upload", gcsUploadHost)
		}
		if resp.GCS.Fields["key"] == "" {
			return nil, fmt.Errorf("the imports sign response has no GCS object key")
		}
		return &signedUpload{provider: "gcs", url: resp.GCS.URL, fields: resp.GCS.Fields}, nil
	default:
		return nil, fmt.Errorf("the imports sign response has neither an S3 nor a GCS signature")
	}
}

// upload POSTs the file to the signed bucket URL and returns the path that
// creates the import from it, the same one the Imports page sends.
//
// It uses its own HTTP client so no Customer.io credential or CLI header can
// reach the storage provider, and it never follows a redirect.
func (up *signedUpload) upload(ctx context.Context, filename string, content []byte, timeout time.Duration) (string, error) {
	body, contentType, err := up.multipartBody(filename, content)
	if err != nil {
		return "", err
	}

	if timeout <= 0 {
		timeout = client.DefaultTimeout // as the API client reads --timeout 0
	}
	hc := &http.Client{
		Transport: bucketTransport, // nil is Go's default transport
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build the storage upload request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := hc.Do(req)
	if err != nil {
		// The url.Error wrapper repeats the URL; the cause is what helps.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "", &bucketUploadError{message: fmt.Sprintf("the upload to %s storage failed: %v", strings.ToUpper(up.provider), err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", &bucketUploadError{status: resp.StatusCode, message: fmt.Sprintf("%s storage answered the upload with a redirect, which is refused", strings.ToUpper(up.provider))}
	}

	// An S3 PostResponse carries Location; an S3 or GCS error document, Message.
	var reply struct {
		Location string `xml:"Location"`
		Message  string `xml:"Message"`
	}
	_ = xml.NewDecoder(io.LimitReader(resp.Body, maxBucketResponseBytes)).Decode(&reply)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.Join(strings.Fields(reply.Message), " ")
		if r := []rune(msg); len(r) > 500 {
			msg = string(r[:500]) + "…"
		}
		if msg == "" {
			msg = "no reason given"
		}
		return "", &bucketUploadError{status: resp.StatusCode, message: fmt.Sprintf("%s storage rejected the upload: %s", strings.ToUpper(up.provider), msg)}
	}

	if up.provider == "gcs" {
		return encodeURI(up.url + up.fields["key"]), nil
	}
	location := strings.TrimSpace(reply.Location)
	if location == "" {
		return "", &bucketUploadError{status: resp.StatusCode, message: "S3 accepted the upload but returned no Location"}
	}
	return location, nil
}

// multipartBody writes every signed field first and the file last, as bucket
// POST policies require, and nothing else.
func (up *signedUpload) multipartBody(filename string, content []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	names := make([]string, 0, len(up.fields))
	for name := range up.fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := w.WriteField(name, up.fields[name]); err != nil {
			return nil, "", fmt.Errorf("encode the storage upload: %w", err)
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", importSignType)
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, "", fmt.Errorf("encode the storage upload: %w", err)
	}
	if _, err := part.Write(content); err != nil {
		return nil, "", fmt.Errorf("encode the storage upload: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, "", fmt.Errorf("encode the storage upload: %w", err)
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

// encodeURI matches JavaScript's encodeURI, which the Imports page applies to
// the GCS object URL; GCS re-encodes the object name the same way.
func encodeURI(s string) string {
	const keep = "-_.!~*'();/?:@&=+$,#"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') || strings.IndexByte(keep, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
