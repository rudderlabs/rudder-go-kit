package filemanager

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	osscredentials "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	osstransport "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/transport"
	aliyuncredentials "github.com/aliyun/credentials-go/credentials"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	kitconfig "github.com/rudderlabs/rudder-go-kit/config"
	"github.com/rudderlabs/rudder-go-kit/logger"
)

const testOSSBucket = "test-bucket"

type ossFakeListObject struct {
	key          string
	lastModified time.Time
}

type ossFakeRequest struct {
	rawQuery      string
	rangeHeader   string
	rangeBehavior string
	securityToken string
	authorization string
}

type ossFakeMultipartUpload struct {
	key   string
	parts map[int][]byte
}

type ossFakeServer struct {
	server *httptest.Server

	mu                  sync.Mutex
	objects             map[string][]byte
	requests            []ossFakeRequest
	listPages           [][]ossFakeListObject
	deleteOmit          map[string]bool
	multipart           map[string]*ossFakeMultipartUpload
	initiatedIDs        []string
	completedIDs        []string
	completedParts      [][]int
	completedSizes      [][]int
	abortedIDs          []string
	failPart            int
	blockPartsAfter     int
	releaseBlockedParts chan struct{}
	failAbort           bool
	delay               time.Duration
	downloadStatus      int
	downloadCode        string
}

func newOSSFakeServer(t *testing.T) *ossFakeServer {
	t.Helper()
	fake := &ossFakeServer{
		objects:    make(map[string][]byte),
		deleteOmit: make(map[string]bool),
		multipart:  make(map[string]*ossFakeMultipartUpload),
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *ossFakeServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-r.Context().Done():
			return
		}
	}

	f.mu.Lock()
	f.requests = append(f.requests, ossFakeRequest{
		rawQuery:      r.URL.RawQuery,
		rangeHeader:   r.Header.Get("Range"),
		rangeBehavior: r.Header.Get("x-oss-range-behavior"),
		securityToken: r.Header.Get("x-oss-security-token"),
		authorization: r.Header.Get("Authorization"),
	})
	f.mu.Unlock()

	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		f.serveList(w, r)
		return
	}
	if r.Method == http.MethodPost {
		if _, ok := r.URL.Query()["delete"]; ok {
			f.serveDelete(w, r)
			return
		}
	}

	prefix := "/" + testOSSBucket + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeOSSError(w, http.StatusBadRequest, "InvalidURI", "expected an IP-endpoint path-style request")
		return
	}
	key := strings.TrimPrefix(r.URL.Path, prefix)
	query := r.URL.Query()
	if r.Method == http.MethodPost {
		if _, ok := query["uploads"]; ok {
			f.serveInitiateMultipart(w, key)
			return
		}
		if uploadID := query.Get("uploadId"); uploadID != "" {
			f.serveCompleteMultipart(w, r, uploadID)
			return
		}
	}
	if uploadID := query.Get("uploadId"); uploadID != "" {
		switch r.Method {
		case http.MethodPut:
			f.serveUploadPart(w, r, uploadID)
			return
		case http.MethodDelete:
			f.serveAbortMultipart(w, uploadID)
			return
		}
	}
	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeOSSError(w, http.StatusBadRequest, "InvalidRequest", err.Error())
			return
		}
		f.mu.Lock()
		f.objects[key] = body
		f.mu.Unlock()
		w.Header().Set("ETag", `"fake-etag"`)
		w.Header().Set("x-oss-request-id", "put-request")
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		f.serveDownload(w, r, key)
	default:
		writeOSSError(w, http.StatusBadRequest, "InvalidRequest", "unexpected request")
	}
}

func (f *ossFakeServer) serveInitiateMultipart(w http.ResponseWriter, key string) {
	f.mu.Lock()
	uploadID := fmt.Sprintf("upload-%d", len(f.initiatedIDs)+1)
	f.multipart[uploadID] = &ossFakeMultipartUpload{key: key, parts: make(map[int][]byte)}
	f.initiatedIDs = append(f.initiatedIDs, uploadID)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-oss-request-id", "initiate-request")
	_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><Bucket>"+testOSSBucket+"</Bucket><Key>"+xmlText(key)+"</Key><UploadId>"+uploadID+"</UploadId></InitiateMultipartUploadResult>")
}

func (f *ossFakeServer) serveUploadPart(w http.ResponseWriter, r *http.Request, uploadID string) {
	partNumber, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil {
		writeOSSError(w, http.StatusBadRequest, "InvalidPart", err.Error())
		return
	}
	if partNumber == f.failPart {
		writeOSSError(w, http.StatusInternalServerError, "InternalError", "injected upload part failure")
		return
	}
	if f.blockPartsAfter > 0 && partNumber > f.blockPartsAfter {
		select {
		case <-r.Context().Done():
		case <-f.releaseBlockedParts:
			writeOSSError(w, http.StatusInternalServerError, "InternalError", "interrupted upload part")
		}
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOSSError(w, http.StatusBadRequest, "InvalidPart", err.Error())
		return
	}
	f.mu.Lock()
	upload, exists := f.multipart[uploadID]
	if exists {
		upload.parts[partNumber] = body
	}
	f.mu.Unlock()
	if !exists {
		writeOSSError(w, http.StatusNotFound, "NoSuchUpload", "unknown upload ID")
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, partNumber))
	w.Header().Set("x-oss-request-id", "part-request")
	w.WriteHeader(http.StatusOK)
}

func (f *ossFakeServer) serveCompleteMultipart(w http.ResponseWriter, r *http.Request, uploadID string) {
	var request struct {
		Parts []struct {
			Number int    `xml:"PartNumber"`
			ETag   string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
		writeOSSError(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	f.mu.Lock()
	upload, exists := f.multipart[uploadID]
	var key string
	var contents []byte
	var numbers []int
	var sizes []int
	if exists {
		key = upload.key
		for _, part := range request.Parts {
			if part.ETag != fmt.Sprintf(`"part-%d"`, part.Number) || upload.parts[part.Number] == nil {
				exists = false
				break
			}
			contents = append(contents, upload.parts[part.Number]...)
			numbers = append(numbers, part.Number)
			sizes = append(sizes, len(upload.parts[part.Number]))
		}
	}
	if exists {
		f.objects[key] = contents
		f.completedIDs = append(f.completedIDs, uploadID)
		f.completedParts = append(f.completedParts, numbers)
		f.completedSizes = append(f.completedSizes, sizes)
		delete(f.multipart, uploadID)
	}
	f.mu.Unlock()
	if !exists {
		writeOSSError(w, http.StatusBadRequest, "InvalidPart", "missing or mismatched part")
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-oss-request-id", "complete-request")
	_, _ = io.WriteString(w, "<CompleteMultipartUploadResult><Bucket>"+testOSSBucket+"</Bucket><Key>"+xmlText(key)+"</Key><ETag>complete-etag</ETag></CompleteMultipartUploadResult>")
}

func (f *ossFakeServer) serveAbortMultipart(w http.ResponseWriter, uploadID string) {
	if f.failAbort {
		writeOSSError(w, http.StatusInternalServerError, "InternalError", "injected abort failure")
		return
	}
	f.mu.Lock()
	f.abortedIDs = append(f.abortedIDs, uploadID)
	delete(f.multipart, uploadID)
	f.mu.Unlock()
	w.Header().Set("x-oss-request-id", "abort-request")
	w.WriteHeader(http.StatusNoContent)
}

func (f *ossFakeServer) serveDownload(w http.ResponseWriter, r *http.Request, key string) {
	if f.downloadStatus != 0 {
		writeOSSError(w, f.downloadStatus, f.downloadCode, "fake download error")
		return
	}
	f.mu.Lock()
	contents, found := f.objects[key]
	f.mu.Unlock()
	if !found {
		writeOSSError(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}
	w.Header().Set("ETag", `"fake-etag"`)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("x-oss-request-id", "get-request")
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		var start, end int
		if strings.HasSuffix(rangeHeader, "-") {
			if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-", &start); err != nil {
				writeOSSError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", err.Error())
				return
			}
			end = len(contents) - 1
		} else if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
			writeOSSError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", err.Error())
			return
		}
		if start < 0 || end < start || start >= len(contents) {
			writeOSSError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "range outside object")
			return
		}
		end = min(end, len(contents)-1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(contents)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(contents[start : end+1])
		return
	}
	_, _ = w.Write(contents)
}

func (f *ossFakeServer) serveList(w http.ResponseWriter, r *http.Request) {
	page := 0
	var objects []ossFakeListObject
	var nextToken string
	if f.listPages != nil {
		if token := r.URL.Query().Get("continuation-token"); token != "" {
			if _, err := fmt.Sscanf(token, "page-%d", &page); err != nil {
				writeOSSError(w, http.StatusBadRequest, "InvalidArgument", err.Error())
				return
			}
		}
		if page < len(f.listPages) {
			objects = f.listPages[page]
		}
		if page+1 < len(f.listPages) {
			nextToken = "page-" + strconv.Itoa(page+1)
		}
	} else {
		marker := r.URL.Query().Get("start-after")
		if token := r.URL.Query().Get("continuation-token"); token != "" {
			marker = strings.TrimPrefix(token, "key-")
		}
		prefix := r.URL.Query().Get("prefix")
		maxKeys, _ := strconv.Atoi(r.URL.Query().Get("max-keys"))
		f.mu.Lock()
		for key := range f.objects {
			if strings.HasPrefix(key, prefix) && key > marker {
				objects = append(objects, ossFakeListObject{key: key})
			}
		}
		f.mu.Unlock()
		sort.Slice(objects, func(i, j int) bool { return objects[i].key < objects[j].key })
		if maxKeys > 0 && len(objects) > maxKeys {
			nextToken = "key-" + objects[maxKeys-1].key
			objects = objects[:maxKeys]
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-oss-request-id", "list-request")
	_, _ = io.WriteString(w, "<ListBucketResult><Name>"+testOSSBucket+"</Name>")
	_, _ = io.WriteString(w, "<Prefix>"+xmlText(r.URL.Query().Get("prefix"))+"</Prefix>")
	_, _ = io.WriteString(w, "<MaxKeys>"+xmlText(r.URL.Query().Get("max-keys"))+"</MaxKeys>")
	_, _ = io.WriteString(w, "<KeyCount>"+strconv.Itoa(len(objects))+"</KeyCount>")
	if nextToken != "" {
		_, _ = io.WriteString(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>"+xmlText(nextToken)+"</NextContinuationToken>")
	} else {
		_, _ = io.WriteString(w, "<IsTruncated>false</IsTruncated>")
	}
	for _, object := range objects {
		modified := object.lastModified
		if modified.IsZero() {
			modified = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
		}
		_, _ = io.WriteString(w, "<Contents><Key>"+xmlText(object.key)+"</Key><LastModified>"+modified.Format(time.RFC3339)+"</LastModified><ETag>&quot;etag&quot;</ETag><Size>1</Size><StorageClass>Standard</StorageClass></Contents>")
	}
	_, _ = io.WriteString(w, "</ListBucketResult>")
}

func (f *ossFakeServer) serveDelete(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
		writeOSSError(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	f.mu.Lock()
	for _, object := range request.Objects {
		delete(f.objects, object.Key)
	}
	omit := maps.Clone(f.deleteOmit)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-oss-request-id", "delete-request")
	_, _ = io.WriteString(w, "<DeleteResult><EncodingType>url</EncodingType>")
	for _, object := range request.Objects {
		if !omit[object.Key] {
			_, _ = io.WriteString(w, "<Deleted><Key>"+xmlText(url.QueryEscape(object.Key))+"</Key></Deleted>")
		}
	}
	_, _ = io.WriteString(w, "</DeleteResult>")
}

func (f *ossFakeServer) lastRequest() ossFakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return ossFakeRequest{}
	}
	return f.requests[len(f.requests)-1]
}

func xmlText(value string) string {
	var output strings.Builder
	_ = xml.EscapeText(&output, []byte(value))
	return output.String()
}

func writeOSSError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-oss-request-id", "error-request")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "<Error><Code>"+xmlText(code)+"</Code><Message>"+xmlText(message)+"</Message><RequestId>error-request</RequestId></Error>")
}

func testOSSConfig(fake *ossFakeServer) map[string]any {
	return map[string]any{
		"bucketName":  testOSSBucket,
		"prefix":      "configured/prefix/",
		"region":      "cn-hangzhou",
		"endPoint":    fake.server.URL,
		"disableSSL":  true,
		"accessKeyID": "test-access-key-id",
		"accessKey":   "test-access-key-secret",
	}
}

func newTestOSSManager(t *testing.T, fake *ossFakeServer) *OSSManager {
	t.Helper()
	manager, err := newOSSManager(kitconfig.New(), testOSSConfig(fake), logger.NOP, func() time.Duration { return time.Minute }, ossManagerOptions{allowInsecureEndpoint: true})
	require.NoError(t, err)
	return manager
}

func productionOSSConfig() map[string]any {
	return map[string]any{
		"bucketName":  testOSSBucket,
		"prefix":      "configured/prefix/",
		"region":      "cn-hangzhou",
		"accessKeyID": "test-access-key-id",
		"accessKey":   "test-access-key-secret",
	}
}

type stubAliyunCredential struct {
	mu        sync.Mutex
	model     *aliyuncredentials.CredentialModel
	err       error
	delay     time.Duration
	active    int
	maxActive int
	calls     int
}

func (s *stubAliyunCredential) GetCredential() (*aliyuncredentials.CredentialModel, error) {
	s.mu.Lock()
	s.active++
	s.calls++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	s.mu.Unlock()
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	return s.model, s.err
}

type testOSSCredentialsProvider struct {
	credentials osscredentials.Credentials
	err         error
}

func (p *testOSSCredentialsProvider) GetCredentials(context.Context) (osscredentials.Credentials, error) {
	return p.credentials, p.err
}

type ossAbortLogRecorder struct {
	logger.Logger
	message string
	fields  []logger.Field
}

func (l *ossAbortLogRecorder) Errorn(message string, fields ...logger.Field) {
	l.message = message
	l.fields = append([]logger.Field(nil), fields...)
}

type ossHTTPClientStub func(*http.Request) (*http.Response, error)

func (s ossHTTPClientStub) Do(request *http.Request) (*http.Response, error) {
	return s(request)
}

type ossSeekableTestBody struct{ io.ReadCloser }

func (*ossSeekableTestBody) IsSeekable() bool { return true }

func startOSSRequestBodyCall(t *testing.T, ctx context.Context) (io.ReadCloser, <-chan error) {
	t.Helper()
	bodySeen := make(chan io.ReadCloser, 1)
	stub := ossHTTPClientStub(func(request *http.Request) (*http.Response, error) {
		bodySeen <- request.Body
		return &http.Response{Body: http.NoBody}, nil
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://example.com/object", &ossSeekableTestBody{io.NopCloser(strings.NewReader("payload"))})
	require.NoError(t, err)
	result := make(chan error, 1)
	client := &ossRequestBodyClient{client: stub}
	go func() {
		response, err := client.Do(request)
		if response != nil {
			if closeErr := response.Body.Close(); closeErr != nil {
				result <- closeErr
				return
			}
		}
		result <- err
	}()
	var body io.ReadCloser
	require.Eventually(t, func() bool {
		select {
		case body = <-bodySeen:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	t.Cleanup(func() { require.NoError(t, body.Close()) })
	return body, result
}

func TestOSSRequestBodyClientWaitsForClose(t *testing.T) {
	body, result := startOSSRequestBodyCall(t, context.Background())
	require.Never(t, func() bool { return len(result) > 0 }, 50*time.Millisecond, time.Millisecond)
	require.NoError(t, body.Close())
	require.Eventually(t, func() bool { return len(result) > 0 }, time.Second, time.Millisecond)
	require.NoError(t, <-result)
}

func TestOSSRequestBodyClientCancellationUnblocksWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, result := startOSSRequestBodyCall(t, ctx)
	cancel()
	require.Eventually(t, func() bool { return len(result) > 0 }, time.Second, time.Millisecond)
	require.NoError(t, <-result)
}

func TestOSSConfigValidationAndRegion(t *testing.T) {
	base := productionOSSConfig()
	for _, test := range []struct {
		name string
		key  string
		want string
	}{
		{name: "bucket", key: "bucketName", want: "bucketName is required"},
		{name: "region", key: "region", want: "region is required"},
		{name: "access key ID", key: "accessKeyID", want: "accessKeyID is required"},
		{name: "access key secret", key: "accessKey", want: "accessKey is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := maps.Clone(base)
			delete(config, test.key)
			_, err := NewOSSManager(kitconfig.New(), config, logger.NOP, nil)
			require.ErrorContains(t, err, test.want)
		})
	}

	roleConfig := maps.Clone(base)
	roleConfig["roleBasedAuth"] = true
	delete(roleConfig, "accessKeyID")
	delete(roleConfig, "accessKey")
	for _, test := range []struct {
		name   string
		modify func(map[string]any, *kitconfig.Config)
		want   string
	}{
		{name: "role ARN", modify: func(c map[string]any, _ *kitconfig.Config) { c["externalID"] = "external" }, want: "iamRoleARN is required"},
		{name: "external ID", modify: func(c map[string]any, _ *kitconfig.Config) { c["iamRoleARN"] = "acs:ram::123:role/test" }, want: "externalID is required"},
		{name: "caller key ID", modify: func(c map[string]any, _ *kitconfig.Config) {
			c["iamRoleARN"], c["externalID"] = "acs:ram::123:role/test", "external"
		}, want: "callerAccessKeyID is required"},
		{name: "caller key secret", modify: func(c map[string]any, conf *kitconfig.Config) {
			c["iamRoleARN"], c["externalID"] = "acs:ram::123:role/test", "external"
			conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", "caller-id")
		}, want: "callerAccessKeySecret is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := maps.Clone(roleConfig)
			conf := kitconfig.New()
			test.modify(config, conf)
			_, err := NewOSSManager(conf, config, logger.NOP, nil)
			require.ErrorContains(t, err, test.want)
		})
	}
	for _, expiration := range []int{899, 3601} {
		t.Run(fmt.Sprintf("invalid role expiration %d", expiration), func(t *testing.T) {
			config := maps.Clone(roleConfig)
			config["iamRoleARN"], config["externalID"] = "acs:ram::123:role/test", "external"
			conf := kitconfig.New()
			conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", "caller-id")
			conf.Set("FileManager.ALIBABA_OSS.callerAccessKeySecret", "caller-secret")
			conf.Set("FileManager.ALIBABA_OSS.roleSessionExpiration", expiration)
			_, err := NewOSSManager(conf, config, logger.NOP, nil)
			require.ErrorContains(t, err, "FileManager.ALIBABA_OSS.roleSessionExpiration must be between 900 and 3600 seconds")
		})
	}

	for configured, expected := range map[string]string{
		" cn-hangzhou ":                         "cn-hangzhou",
		"oss-cn-hangzhou":                       "cn-hangzhou",
		"oss-cn-hangzhou.aliyuncs.com":          "cn-hangzhou",
		"oss-cn-hangzhou-internal.aliyuncs.com": "cn-hangzhou",
	} {
		t.Run("normalize "+configured, func(t *testing.T) {
			config := maps.Clone(base)
			config["region"] = configured
			manager, err := NewOSSManager(kitconfig.New(), config, logger.NOP, nil)
			require.NoError(t, err)
			require.Equal(t, expected, manager.config.Region)
		})
	}
}

func TestOSSEndpointValidation(t *testing.T) {
	for _, test := range []struct {
		name   string
		modify func(map[string]any)
		want   string
	}{
		{name: "disable SSL", modify: func(c map[string]any) { c["disableSSL"] = true }, want: "disableSSL is test only"},
		{name: "http endpoint", modify: func(c map[string]any) { c["endPoint"] = "http://oss-cn-hangzhou.aliyuncs.com" }, want: "must use https"},
		{name: "arbitrary https endpoint", modify: func(c map[string]any) { c["endPoint"] = "https://collector.example.com" }, want: "must be an aliyuncs.com host"},
		{name: "missing scheme with path", modify: func(c map[string]any) { c["endPoint"] = "//oss-cn-hangzhou.aliyuncs.com" }, want: "must include https scheme"},
		{name: "scheme-less endpoint with allowlist suffix in path", modify: func(c map[string]any) { c["endPoint"] = "evil.com/x.aliyuncs.com" }, want: "must not include userinfo, a path, or a query"},
		{name: "scheme-less endpoint with allowlist suffix in query", modify: func(c map[string]any) { c["endPoint"] = "evil.com?x=.aliyuncs.com" }, want: "must not include userinfo, a path, or a query"},
		{name: "scheme-less endpoint with userinfo", modify: func(c map[string]any) { c["endPoint"] = "user@evil.com" }, want: "must not include userinfo, a path, or a query"},
		{name: "endpoint with path", modify: func(c map[string]any) { c["endPoint"] = "https://oss-cn-hangzhou.aliyuncs.com/proxy" }, want: "must not include userinfo, a path, or a query"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := productionOSSConfig()
			test.modify(config)
			_, err := NewOSSManager(kitconfig.New(), config, logger.NOP, nil)
			require.ErrorContains(t, err, test.want)
		})
	}

	config := productionOSSConfig()
	config["endPoint"] = "oss-cn-hangzhou.aliyuncs.com"
	manager, err := NewOSSManager(kitconfig.New(), config, logger.NOP, nil)
	require.NoError(t, err)
	require.Equal(t, "oss-cn-hangzhou.aliyuncs.com", manager.config.EndPoint)

	for _, endpoint := range []string{
		"https://oss-cn-hangzhou.aliyuncs.com",
		"https://oss-cn-hangzhou.aliyuncs.com/",
	} {
		config = productionOSSConfig()
		config["endPoint"] = endpoint
		manager, err = NewOSSManager(kitconfig.New(), config, logger.NOP, nil)
		require.NoError(t, err)
		require.Equal(t, "https://oss-cn-hangzhou.aliyuncs.com", manager.config.EndPoint)
	}

	fake := newOSSFakeServer(t)
	config = testOSSConfig(fake)
	config["endPoint"] = fake.server.URL + "/"
	manager, err = newOSSManager(kitconfig.New(), config, logger.NOP, nil, ossManagerOptions{allowInsecureEndpoint: true})
	require.NoError(t, err)
	require.Equal(t, fake.server.URL, manager.config.EndPoint)
	_, err = manager.UploadReader(context.Background(), "trailing-slash.txt", strings.NewReader("payload"))
	require.NoError(t, err)
	require.Equal(t, []byte("payload"), fake.objects["trailing-slash.txt"])
}

func TestOSSRolePrecedenceAndTokenPropagation(t *testing.T) {
	fake := newOSSFakeServer(t)
	config := testOSSConfig(fake)
	config["roleBasedAuth"] = true
	config["iamRoleARN"] = "acs:ram::123:role/test"
	config["externalID"] = "external"
	config["accessKeyID"] = "ignored-static-id"
	config["accessKey"] = "ignored-static-secret"
	conf := kitconfig.New()
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", "caller-id")
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeySecret", "caller-secret")
	provider := &testOSSCredentialsProvider{credentials: osscredentials.Credentials{
		AccessKeyID: "role-id", AccessKeySecret: "role-secret", SecurityToken: "role-token",
	}}
	manager, err := newOSSManager(conf, config, logger.NOP, nil, ossManagerOptions{credentialsProvider: provider, allowInsecureEndpoint: true})
	require.NoError(t, err)
	require.Same(t, provider, manager.credentialsProvider)
	require.Equal(t, ossRoleSessionName, manager.config.RoleSessionName)

	_, err = manager.UploadReader(context.Background(), "role/object.txt", strings.NewReader("role payload"))
	require.NoError(t, err)
	request := fake.lastRequest()
	require.Equal(t, "role-token", request.securityToken)
	require.Contains(t, request.authorization, "role-id")
	require.NotContains(t, request.authorization, "ignored-static-id")
}

func TestOSSRoleCredentialsProviderFakeSTS(t *testing.T) {
	var (
		handlerMu  sync.Mutex
		form       url.Values
		handlerErr error
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var parsedForm url.Values
		if err == nil {
			parsedForm, err = url.ParseQuery(string(body))
		}
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := io.WriteString(w, `{"RequestId":"request-id","Credentials":{"AccessKeyId":"role-id","AccessKeySecret":"role-secret","SecurityToken":"role-token","Expiration":"`+time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05Z")+`"}}`)
		handlerMu.Lock()
		defer handlerMu.Unlock()
		form = parsedForm
		if err != nil {
			handlerErr = err
		} else if writeErr != nil {
			handlerErr = writeErr
		}
	}))
	defer server.Close()

	runOSSSTSSubprocess(t, server, "credentials")
	handlerMu.Lock()
	require.NoError(t, handlerErr)
	observedForm := maps.Clone(form)
	handlerMu.Unlock()
	require.Equal(t, "workspace-id", observedForm.Get("ExternalId"))
	require.Equal(t, ossRoleSessionName, observedForm.Get("RoleSessionName"))
	require.Equal(t, "3600", observedForm.Get("DurationSeconds"))
}

func TestOSSRoleCredentialsProviderFakeSTSRefresh(t *testing.T) {
	var mu sync.Mutex
	var calls int
	var durations []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls++
		call := calls
		durations = append(durations, form.Get("DurationSeconds"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"RequestId":"request-id","Credentials":{"AccessKeyId":"role-id-%d","AccessKeySecret":"role-secret-%d","SecurityToken":"role-token-%d","Expiration":"%s"}}`,
			call, call, call, time.Now().Add(2*time.Minute).UTC().Format("2006-01-02T15:04:05Z"))
	}))
	defer server.Close()

	runOSSSTSSubprocess(t, server, "refresh")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, calls, "credentials-go should refresh when STS expiry is within 180 seconds")
	require.Equal(t, []string{"900", "900"}, durations)
}

func TestOSSRoleCredentialsProviderTransportErrorRedactsSTSQuery(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := listener.Addr().String()
	require.NoError(t, listener.Close())

	const callerID = "caller-id-must-not-leak"
	conf := kitconfig.New()
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", callerID)
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeySecret", "caller-secret")
	conf.Set("FileManager.ALIBABA_OSS.stsEndpoint", endpoint)
	config := productionOSSConfig()
	config["roleBasedAuth"] = true
	config["iamRoleARN"] = "acs:ram::123:role/test"
	config["externalID"] = "workspace-id"
	manager, err := NewOSSManager(conf, config, logger.NOP, func() time.Duration { return 5 * time.Second })
	require.NoError(t, err)

	_, err = manager.credentialsProvider.GetCredentials(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), callerID)
	require.NotContains(t, err.Error(), "Signature=")
	requestError, ok := errors.AsType[*url.Error](err)
	require.True(t, ok)
	require.Equal(t, "Post", requestError.Op)
	require.ErrorContains(t, requestError.Err, "connection refused")
	require.Equal(t, "https://"+endpoint, requestError.URL)
	require.NotContains(t, requestError.URL, "?")
}

func TestOSSRoleCredentialsProviderConcurrencyAndNilExpires(t *testing.T) {
	id, secret, token := "role-id", "role-secret", "security-token"
	stub := &stubAliyunCredential{
		model: &aliyuncredentials.CredentialModel{AccessKeyId: &id, AccessKeySecret: &secret, SecurityToken: &token},
		delay: 2 * time.Millisecond,
	}
	provider := &ossRoleCredentialsProvider{credential: stub}
	const workers = 24
	results := make(chan osscredentials.Credentials, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			credentials, err := provider.GetCredentials(context.Background())
			results <- credentials
			errs <- err
		})
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for credentials := range results {
		require.Equal(t, id, credentials.AccessKeyID)
		require.Equal(t, secret, credentials.AccessKeySecret)
		require.Equal(t, token, credentials.SecurityToken)
		require.Nil(t, credentials.Expires)
	}
	stub.mu.Lock()
	require.Equal(t, workers, stub.calls)
	require.Equal(t, 1, stub.maxActive)
	stub.mu.Unlock()

	nilProvider := &ossRoleCredentialsProvider{credential: &stubAliyunCredential{model: &aliyuncredentials.CredentialModel{}}}
	credentials, err := nilProvider.GetCredentials(context.Background())
	require.NoError(t, err)
	require.Equal(t, osscredentials.Credentials{}, credentials)

	failing := &ossRoleCredentialsProvider{credential: &stubAliyunCredential{err: errors.New("STS unavailable")}}
	_, err = failing.GetCredentials(context.Background())
	require.ErrorContains(t, err, "retrieving Alibaba role credentials")
	require.ErrorContains(t, err, "STS unavailable")
}

func TestOSSUploadReaderUploadAndEmptyFile(t *testing.T) {
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)

	uploaded, err := manager.UploadReader(context.Background(), "/reader/object with space.txt", strings.NewReader("reader payload"))
	require.NoError(t, err)
	require.Equal(t, "reader/object with space.txt", uploaded.ObjectName)
	require.Equal(t, []byte("reader payload"), fake.objects[uploaded.ObjectName])
	require.Equal(t, "https://"+testOSSBucket+".oss-cn-hangzhou.aliyuncs.com/reader/object%20with%20space.txt", uploaded.Location)

	file, err := os.Create(path.Join(t.TempDir(), "payload.txt"))
	require.NoError(t, err)
	_, err = file.WriteString("file payload")
	require.NoError(t, err)
	_, err = file.Seek(0, io.SeekStart)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	uploaded, err = manager.Upload(context.Background(), file, "one", "two")
	require.NoError(t, err)
	expectedKey := "configured/prefix/one/two/payload.txt"
	require.Equal(t, expectedKey, uploaded.ObjectName)
	require.Equal(t, []byte("file payload"), fake.objects[expectedKey])

	empty, err := os.Create(path.Join(t.TempDir(), "empty.txt"))
	require.NoError(t, err)
	defer func() { require.NoError(t, empty.Close()) }()
	uploaded, err = manager.Upload(context.Background(), empty, "empty")
	require.NoError(t, err)
	require.Equal(t, "configured/prefix/empty/empty.txt", uploaded.ObjectName)
	require.Empty(t, fake.objects[uploaded.ObjectName])

	_, err = manager.UploadReader(context.Background(), "///", strings.NewReader("invalid"))
	require.ErrorContains(t, err, "object name cannot be empty")
}

func TestOSSSDKDebugLoggingDoesNotExposeCredentials(t *testing.T) {
	t.Setenv("OSS_SDK_LOG_LEVEL", "debug")
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	const accessKeyID = "debug-log-access-key-id"
	const securityToken = "debug-log-security-token"
	manager.credentialsProvider = &testOSSCredentialsProvider{credentials: osscredentials.Credentials{
		AccessKeyID: accessKeyID, AccessKeySecret: "debug-log-secret", SecurityToken: securityToken,
	}}

	var sdkLog bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&sdkLog)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	_, err := manager.UploadReader(context.Background(), "debug-log.txt", strings.NewReader("payload"))
	require.NoError(t, err)
	request := fake.lastRequest()
	require.Equal(t, securityToken, request.securityToken)
	require.Contains(t, request.authorization, accessKeyID)
	require.NotContains(t, sdkLog.String(), "Authorization")
	require.NotContains(t, sdkLog.String(), securityToken)
	require.NotContains(t, sdkLog.String(), accessKeyID)
}

func newOSSMultipartTestFile(t *testing.T, size int) (*os.File, []byte) {
	t.Helper()
	file, err := os.Create(path.Join(t.TempDir(), "multipart.bin"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	contents := bytes.Repeat([]byte{0x00, 0x7f, 0xff, 0x42}, size/4)
	_, err = file.Write(contents)
	require.NoError(t, err)
	_, err = file.Seek(0, io.SeekStart)
	require.NoError(t, err)
	return file, contents
}

func TestOSSUploadMultipartSuccess(t *testing.T) {
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	file, contents := newOSSMultipartTestFile(t, 13<<20)
	uploaded, err := manager.Upload(context.Background(), file, "multipart")
	require.NoError(t, err)
	require.Equal(t, "configured/prefix/multipart/multipart.bin", uploaded.ObjectName)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Equal(t, []string{"upload-1"}, fake.initiatedIDs)
	require.Equal(t, []string{"upload-1"}, fake.completedIDs)
	require.Equal(t, [][]int{{1, 2, 3}}, fake.completedParts)
	require.Equal(t, [][]int{{6 << 20, 6 << 20, 1 << 20}}, fake.completedSizes)
	require.Equal(t, len(contents), fake.completedSizes[0][0]+fake.completedSizes[0][1]+fake.completedSizes[0][2])
	require.Empty(t, fake.abortedIDs)
	require.Equal(t, contents, fake.objects[uploaded.ObjectName])
}

func TestOSSUploadMultipartUsesCurrentFilePosition(t *testing.T) {
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	file, contents := newOSSMultipartTestFile(t, 14<<20)
	_, err := file.Seek(1<<20, io.SeekStart)
	require.NoError(t, err)

	uploaded, err := manager.Upload(context.Background(), file, "multipart")
	require.NoError(t, err)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Equal(t, []string{"upload-1"}, fake.initiatedIDs)
	require.Equal(t, [][]int{{6 << 20, 6 << 20, 1 << 20}}, fake.completedSizes)
	require.Equal(t, contents[1<<20:], fake.objects[uploaded.ObjectName])
}

func TestOSSUploadMultipartFailureAborts(t *testing.T) {
	fake := newOSSFakeServer(t)
	fake.failPart = 2
	manager := newTestOSSManager(t, fake)
	file, _ := newOSSMultipartTestFile(t, 13<<20)
	_, err := manager.Upload(context.Background(), file, "multipart")
	require.Error(t, err)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Equal(t, []string{"upload-1"}, fake.initiatedIDs)
	require.Equal(t, fake.initiatedIDs, fake.abortedIDs)
	require.Empty(t, fake.completedIDs)
	require.NotContains(t, fake.objects, "configured/prefix/multipart/multipart.bin")
	partAttempts := 0
	for _, request := range fake.requests {
		query, err := url.ParseQuery(request.rawQuery)
		require.NoError(t, err)
		if query.Get("partNumber") == "2" {
			partAttempts++
		}
	}
	require.Greater(t, partAttempts, 1, "multipart part failures must still be retried")
}

func runCanceledOSSMultipart(t *testing.T, fake *ossFakeServer, log logger.Logger) error {
	t.Helper()
	fake.blockPartsAfter = 1
	fake.releaseBlockedParts = make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-fake.releaseBlockedParts:
		default:
			close(fake.releaseBlockedParts)
		}
	})
	manager := newTestOSSManager(t, fake)
	manager.logger = log
	file, _ := newOSSMultipartTestFile(t, 13<<20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := manager.Upload(ctx, file, "multipart")
		result <- err
	}()
	require.Eventually(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		upload := fake.multipart["upload-1"]
		return upload != nil && len(upload.parts[1]) > 0
	}, 5*time.Second, 5*time.Millisecond, "first multipart part should be stored before cancellation")
	cancel()
	close(fake.releaseBlockedParts)
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("canceled multipart upload did not return")
		return nil
	}
}

func TestOSSUploadMultipartCancellationAborts(t *testing.T) {
	fake := newOSSFakeServer(t)
	err := runCanceledOSSMultipart(t, fake, logger.NOP)
	require.ErrorIs(t, err, context.Canceled)
	uploadErr, ok := errors.AsType[*oss.UploadError](err)
	require.True(t, ok)
	require.Equal(t, "upload-1", uploadErr.UploadId)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Equal(t, []string{"upload-1"}, fake.initiatedIDs)
	require.Contains(t, fake.abortedIDs, "upload-1")
	require.Empty(t, fake.multipart)
	require.Empty(t, fake.completedIDs)
	require.NotContains(t, fake.objects, "configured/prefix/multipart/multipart.bin")
}

func TestOSSUploadMultipartCancellationLogsAbortFailure(t *testing.T) {
	fake := newOSSFakeServer(t)
	fake.failAbort = true
	log := &ossAbortLogRecorder{Logger: logger.NOP}
	err := runCanceledOSSMultipart(t, fake, log)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "injected abort failure")
	require.Equal(t, "Alibaba OSS multipart abort failed", log.message)
	require.Len(t, log.fields, 2)
	require.Equal(t, "error", log.fields[0].Name())
	loggedErr, ok := log.fields[0].Value().(error)
	require.True(t, ok)
	require.EqualError(t, loggedErr, "injected abort failure")
	require.Equal(t, "errorCode", log.fields[1].Name())
	require.Equal(t, "InternalError", log.fields[1].Value())
}

func TestOSSDownloadRangesAndErrors(t *testing.T) {
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	key := "dir/object.txt"
	fake.objects[key] = []byte("0123456789abcdefghij")

	var output bytesWriterAt
	require.NoError(t, manager.Download(context.Background(), &output, key))
	require.Equal(t, "0123456789abcdefghij", output.String())
	require.Empty(t, fake.lastRequest().rangeHeader)

	output = bytesWriterAt{}
	require.NoError(t, manager.Download(context.Background(), &output, key, WithDownloadOffSetAndLength(5, 10)))
	require.Equal(t, "56789abcde", output.String())
	require.Equal(t, "bytes=5-14", fake.lastRequest().rangeHeader)
	require.Equal(t, "standard", fake.lastRequest().rangeBehavior)

	output = bytesWriterAt{}
	require.NoError(t, manager.Download(context.Background(), &output, key, WithDownloadOffSet(10)))
	require.Equal(t, "abcdefghij", output.String())
	require.Equal(t, "bytes=10-", fake.lastRequest().rangeHeader)
	require.Equal(t, "standard", fake.lastRequest().rangeBehavior)

	output = bytesWriterAt{}
	require.NoError(t, manager.Download(context.Background(), &output, key, WithDownloadOffSetAndLength(15, 100)))
	require.Equal(t, "fghij", output.String())
	require.Equal(t, "bytes=15-114", fake.lastRequest().rangeHeader)
	require.Equal(t, "standard", fake.lastRequest().rangeBehavior)

	output = bytesWriterAt{}
	err := manager.Download(context.Background(), &output, key, WithDownloadOffSet(20))
	require.Error(t, err)
	var invalidRange *oss.ServiceError
	require.ErrorAs(t, err, &invalidRange)
	require.Equal(t, http.StatusRequestedRangeNotSatisfiable, invalidRange.StatusCode)
	require.Empty(t, output.String())
	require.Equal(t, "standard", fake.lastRequest().rangeBehavior)

	err = manager.Download(context.Background(), &output, "missing.txt")
	require.ErrorIs(t, err, ErrKeyNotFound)

	fake.downloadStatus = http.StatusForbidden
	fake.downloadCode = "AccessDenied"
	err = manager.Download(context.Background(), &output, key)
	var serviceError *oss.ServiceError
	require.ErrorAs(t, err, &serviceError)
	require.Equal(t, "AccessDenied", serviceError.Code)
}

func TestOSSListPaginationExhaustionAndMaxClamp(t *testing.T) {
	modified := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	fake := newOSSFakeServer(t)
	fake.listPages = [][]ossFakeListObject{
		{{key: "prefix/a", lastModified: modified}, {key: "prefix/b"}},
		{{key: "prefix/c"}},
	}
	manager := newTestOSSManager(t, fake)
	session := manager.ListFilesWithPrefix(context.Background(), "prefix/0", "/prefix/", 5000)
	first, err := session.Next()
	require.NoError(t, err)
	require.Equal(t, []string{"prefix/a", "prefix/b"}, fileInfoKeys(first))
	require.Equal(t, modified, first[0].LastModified)
	firstQuery, err := url.ParseQuery(fake.requests[0].rawQuery)
	require.NoError(t, err)
	require.Equal(t, "prefix/", firstQuery.Get("prefix"))
	require.Equal(t, "prefix/0", firstQuery.Get("start-after"))
	require.Equal(t, "1000", firstQuery.Get("max-keys"))
	require.Equal(t, "url", firstQuery.Get("encoding-type"))

	second, err := session.Next()
	require.NoError(t, err)
	require.Equal(t, []string{"prefix/c"}, fileInfoKeys(second))
	secondQuery, err := url.ParseQuery(fake.requests[1].rawQuery)
	require.NoError(t, err)
	require.Equal(t, "page-1", secondQuery.Get("continuation-token"))
	require.Empty(t, secondQuery.Get("start-after"))
	third, err := session.Next()
	require.NoError(t, err)
	require.Nil(t, third)
	require.Len(t, fake.requests, 2)

	zeroFake := newOSSFakeServer(t)
	zeroFake.listPages = [][]ossFakeListObject{{{key: "should-not-be-returned"}}}
	zeroManager := newTestOSSManager(t, zeroFake)
	for _, maxItems := range []int64{0, -10} {
		listed, err := zeroManager.ListFilesWithPrefix(context.Background(), "", "", maxItems).Next()
		require.NoError(t, err)
		require.Nil(t, listed)
	}
	require.Empty(t, zeroFake.requests, "non-positive maxItems should not issue a list request")
}

func TestOSSListStartAfterPreservesTrailingSpace(t *testing.T) {
	fake := newOSSFakeServer(t)
	fake.objects["prefix/a "] = []byte("a")
	fake.objects["prefix/b"] = []byte("b")
	manager := newTestOSSManager(t, fake)
	first, err := manager.ListFilesWithPrefix(context.Background(), "", "prefix/", 1).Next()
	require.NoError(t, err)
	require.Equal(t, []string{"prefix/a "}, fileInfoKeys(first))
	resumed, err := manager.ListFilesWithPrefix(context.Background(), "prefix/a ", "prefix/", 1).Next()
	require.NoError(t, err)
	require.Equal(t, []string{"prefix/b"}, fileInfoKeys(resumed))
	query, err := url.ParseQuery(fake.lastRequest().rawQuery)
	require.NoError(t, err)
	require.Equal(t, "prefix/a ", query.Get("start-after"))
}

func TestOSSDeleteHappyNonexistentAndPartialReconciliation(t *testing.T) {
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	fake.objects["a"] = []byte("a")
	fake.objects["b"] = []byte("b")
	require.NoError(t, manager.Delete(context.Background(), nil))
	require.Empty(t, fake.requests)
	require.NoError(t, manager.Delete(context.Background(), []string{"a", "missing", "b"}))
	require.NotContains(t, fake.objects, "a")
	require.NotContains(t, fake.objects, "b")
	query, err := url.ParseQuery(fake.lastRequest().rawQuery)
	require.NoError(t, err)
	_, hasDelete := query["delete"]
	require.True(t, hasDelete)
	require.Equal(t, "url", query.Get("encoding-type"))

	fake.objects["leading/delete.txt"] = []byte("leading")
	require.NoError(t, manager.Delete(context.Background(), []string{"/leading/delete.txt"}))
	require.NotContains(t, fake.objects, "leading/delete.txt")

	fake.deleteOmit["second"] = true
	err = manager.Delete(context.Background(), []string{"first", "second", "third"})
	require.ErrorContains(t, err, "omitted 1 requested keys: second")
}

func TestOSSDeleteURLDecodedResponseKeys(t *testing.T) {
	keys := []string{
		"directory/space key.txt",
		"directory/literal+plus.txt",
		"directory/percent%key.txt",
		"directory/日本語-данные.txt",
	}
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	for _, key := range keys {
		fake.objects[key] = []byte("x")
	}
	require.NoError(t, manager.Delete(context.Background(), keys))
	for _, key := range keys {
		require.NotContains(t, fake.objects, key)
	}
}

func TestOSSLocationParserPublicInternalAndCustom(t *testing.T) {
	fake := newOSSFakeServer(t)
	manager := newTestOSSManager(t, fake)
	key := "dir/a + b%/日本語.txt"
	encoded := escapeOSSObjectName(key)
	locations := []string{
		objectURL(testOSSBucket, "cn-hangzhou", key),
		"https://" + testOSSBucket + ".oss-cn-hangzhou-internal.aliyuncs.com/" + encoded,
		fake.server.URL + "/" + testOSSBucket + "/" + encoded + "?signature=secret#fragment",
	}
	for _, location := range locations {
		actual, err := manager.GetObjectNameFromLocation(location)
		require.NoError(t, err)
		require.Equal(t, key, actual)
		require.Equal(t, key, manager.GetDownloadKeyFromFileLocation(location))
	}

	for _, test := range []struct {
		bucket   string
		location string
	}{
		{bucket: "oss", location: "https://oss-cn-hangzhou.aliyuncs.com/oss/events.json"},
		{bucket: "aliyuncs", location: "https://oss-cn-hangzhou.aliyuncs.com/aliyuncs/events.json"},
		{bucket: "cn", location: "https://oss-cn-hangzhou.aliyuncs.com/cn/events.json"},
	} {
		collisionManager := &OSSManager{config: &OSSConfig{Bucket: test.bucket}}
		actual, err := collisionManager.GetObjectNameFromLocation(test.location)
		require.NoError(t, err)
		require.Equal(t, "events.json", actual)
	}

	_, err := manager.GetObjectNameFromLocation("https://example.com/%zz")
	require.ErrorContains(t, err, "parsing Alibaba OSS location")
	_, err = manager.GetObjectNameFromLocation("https://bucket.oss-cn-hangzhou.aliyuncs.com/key/%zz?security-token=fake-token&Signature=fake-signature")
	require.EqualError(t, err, `parsing Alibaba OSS location: invalid URL escape "%zz"`)
	require.NotContains(t, err.Error(), "fake-token")
	require.NotContains(t, err.Error(), "fake-signature")
}

func TestOSSMapErrorNoSuchKeyAndRedaction(t *testing.T) {
	require.Nil(t, mapOSSError(nil))
	plain := errors.New("plain error")
	require.Same(t, plain, mapOSSError(plain))

	missing := &oss.ServiceError{Code: "NoSuchKey", StatusCode: http.StatusNotFound}
	require.ErrorIs(t, mapOSSError(missing), ErrKeyNotFound)

	serviceError := &oss.ServiceError{
		Code:          "AccessDenied",
		Message:       "denied",
		StatusCode:    http.StatusForbidden,
		Snapshot:      []byte("response-secret"),
		Headers:       http.Header{"Authorization": []string{"header-secret"}},
		RequestTarget: "GET https://example.com/" + testOSSBucket + "/key?security-token=query-secret&x=1",
	}
	mapped := mapOSSError(serviceError)
	var sanitized *oss.ServiceError
	require.ErrorAs(t, mapped, &sanitized)
	require.NotSame(t, serviceError, sanitized)
	require.Nil(t, sanitized.Snapshot)
	require.Nil(t, sanitized.Headers)
	require.Equal(t, "GET https://example.com/"+testOSSBucket+"/key", sanitized.RequestTarget)
	require.NotContains(t, mapped.Error(), "response-secret")
	require.NotContains(t, mapped.Error(), "header-secret")
	require.NotContains(t, mapped.Error(), "query-secret")
	require.Equal(t, []byte("response-secret"), serviceError.Snapshot, "mapping must not mutate the SDK error")

	require.Equal(t, "POST /bucket/key", stripOSSRequestQuery("POST /bucket/key?token=secret"))
	require.Equal(t, "/bucket/key", stripOSSRequestQuery("/bucket/key?token=secret"))
}

func TestOSSTimeout(t *testing.T) {
	fake := newOSSFakeServer(t)
	fake.delay = 100 * time.Millisecond
	manager := newTestOSSManager(t, fake)
	manager.SetTimeout(time.Millisecond)
	_, err := manager.UploadReader(context.Background(), "slow.txt", strings.NewReader("payload"))
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOSSRoleCredentialsProviderHonorsContextDeadline(t *testing.T) {
	id, secret := "role-id", "role-secret"
	provider := &ossRoleCredentialsProvider{credential: &stubAliyunCredential{
		model: &aliyuncredentials.CredentialModel{AccessKeyId: &id, AccessKeySecret: &secret},
		delay: 100 * time.Millisecond,
	}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_, err := provider.GetCredentials(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	fake := newOSSFakeServer(t)
	config := testOSSConfig(fake)
	config["roleBasedAuth"] = true
	config["iamRoleARN"] = "acs:ram::123:role/test"
	config["externalID"] = "external"
	conf := kitconfig.New()
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", "caller-id")
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeySecret", "caller-secret")
	manager, err := newOSSManager(conf, config, logger.NOP, nil, ossManagerOptions{credentialsProvider: provider, allowInsecureEndpoint: true})
	require.NoError(t, err)
	manager.SetTimeout(time.Millisecond)
	_, err = manager.UploadReader(context.Background(), "role-timeout.txt", strings.NewReader("payload"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOSSRoleCredentialsProviderDelayedFakeSTSHonorsManagerTimeout(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"RequestId":"request-id","Credentials":{"AccessKeyId":"role-id","AccessKeySecret":"role-secret","SecurityToken":"role-token","Expiration":"`+time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05Z")+`"}}`)
	}))
	defer server.Close()

	runOSSSTSSubprocess(t, server, "deadline")
}

// Go caches system roots on first use. A child process makes the fake STS CA available
// before any test or package can initialize TLS, even when the suite is shuffled.
func runOSSSTSSubprocess(t *testing.T, server *httptest.Server, mode string) {
	t.Helper()
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	certificateFile := path.Join(t.TempDir(), "sts-ca.pem")
	require.NoError(t, os.WriteFile(certificateFile, certificatePEM, 0o600))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOSSSTSSubprocess$")
	command.Env = append(os.Environ(),
		"SSL_CERT_FILE="+certificateFile,
		"RUDDER_GO_KIT_OSS_STS_TEST_MODE="+mode,
		"RUDDER_GO_KIT_OSS_STS_TEST_ENDPOINT="+strings.TrimPrefix(server.URL, "https://"),
	)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestOSSSTSSubprocess(t *testing.T) {
	mode := os.Getenv("RUDDER_GO_KIT_OSS_STS_TEST_MODE")
	if mode == "" {
		t.Skip("fake STS subprocess helper")
	}
	config := productionOSSConfig()
	config["roleBasedAuth"] = true
	config["iamRoleARN"] = "acs:ram::123:role/test"
	config["externalID"] = "workspace-id"
	delete(config, "accessKeyID")
	delete(config, "accessKey")
	conf := kitconfig.New()
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", "caller-id")
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeySecret", "caller-secret")
	conf.Set("FileManager.ALIBABA_OSS.stsEndpoint", os.Getenv("RUDDER_GO_KIT_OSS_STS_TEST_ENDPOINT"))
	if mode == "refresh" {
		conf.Set("FileManager.ALIBABA_OSS.roleSessionExpiration", 900)
	}
	manager, err := NewOSSManager(conf, config, logger.NOP, nil)
	require.NoError(t, err)

	switch mode {
	case "credentials":
		credentials, err := manager.credentialsProvider.GetCredentials(context.Background())
		require.NoError(t, err)
		require.Equal(t, "role-id", credentials.AccessKeyID)
		require.Equal(t, "role-token", credentials.SecurityToken)
	case "deadline":
		manager.SetTimeout(time.Millisecond)
		_, err := manager.UploadReader(context.Background(), "role-fake-sts-timeout.txt", strings.NewReader("payload"))
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case "refresh":
		first, err := manager.credentialsProvider.GetCredentials(context.Background())
		require.NoError(t, err)
		require.Equal(t, "role-id-1", first.AccessKeyID)
		second, err := manager.credentialsProvider.GetCredentials(context.Background())
		require.NoError(t, err)
		require.Equal(t, "role-id-2", second.AccessKeyID)
		require.NotEqual(t, first.SecurityToken, second.SecurityToken)
	default:
		t.Fatalf("unknown fake STS subprocess mode %q", mode)
	}
}

func TestOSSFactoryAndEnvironmentConfig(t *testing.T) {
	conf := kitconfig.New()
	conf.Set("FileManager.ALIBABA_OSS.timeout", "3s")
	factoryConfig := productionOSSConfig()
	factoryConfig["endPoint"] = "https://oss-cn-hangzhou.aliyuncs.com"
	manager, err := New(&Settings{Provider: "ALIBABA_OSS", Config: factoryConfig, Logger: logger.NOP, Conf: conf})
	require.NoError(t, err)
	require.IsType(t, &OSSManager{}, manager)
	require.Equal(t, 3*time.Second, manager.(*OSSManager).getTimeout())
	require.Equal(t, "configured/prefix/", manager.Prefix())

	t.Setenv("ALIBABA_OSS_REGION", "cn-shanghai")
	t.Setenv("ALIBABA_OSS_ENDPOINT", "https://custom.example")
	t.Setenv("ALIBABA_OSS_ACCESS_KEY_ID", "env-id")
	t.Setenv("ALIBABA_OSS_SECRET_ACCESS_KEY", "env-secret")
	environment := GetProviderConfigFromEnv(ProviderConfigOpts{
		Provider: "ALIBABA_OSS", Bucket: "env-bucket", Prefix: "env-prefix", Config: kitconfig.New(),
	})
	require.Equal(t, "env-bucket", environment["bucketName"])
	require.Equal(t, "env-prefix", environment["prefix"])
	require.Equal(t, "cn-shanghai", environment["region"])
	require.Equal(t, "https://custom.example", environment["endPoint"])
	require.Equal(t, "env-id", environment["accessKeyID"])
	require.Equal(t, "env-secret", environment["accessKey"])
}

func TestOSSLive(t *testing.T) {
	manager := newOSSLiveStaticManager(t)
	prefix := "rudder-go-kit-test/" + uuid.NewString()
	key := prefix + "/roundtrip.txt"
	verboseExisting := prefix + "/verbose-existing.txt"
	encodedKeys := []string{
		prefix + "/space key.txt",
		prefix + "/literal+plus.txt",
		prefix + "/percent%key.txt",
		prefix + "/日本語.txt",
	}
	cleanupKeys := append([]string{key, verboseExisting}, encodedKeys...)
	t.Cleanup(func() { _ = manager.Delete(context.Background(), cleanupKeys) })

	contents := []byte("0123456789abcdefghij")
	uploaded, err := manager.UploadReader(context.Background(), key, bytes.NewReader(contents))
	require.NoError(t, err)
	require.Equal(t, key, uploaded.ObjectName)
	listed, err := manager.ListFilesWithPrefix(context.Background(), "", prefix+"/round", 10).Next()
	require.NoError(t, err)
	require.Equal(t, []string{key}, fileInfoKeys(listed))

	var output bytesWriterAt
	require.NoError(t, manager.Download(context.Background(), &output, key))
	require.Equal(t, contents, output.Bytes())
	output = bytesWriterAt{}
	require.NoError(t, manager.Download(context.Background(), &output, key, WithDownloadOffSetAndLength(5, 10)))
	require.Equal(t, contents[5:15], output.Bytes())
	objectName, err := manager.GetObjectNameFromLocation(uploaded.Location)
	require.NoError(t, err)
	require.Equal(t, key, objectName)

	_, err = manager.UploadReader(context.Background(), key, strings.NewReader("overwritten"))
	require.NoError(t, err)
	_, err = manager.UploadReader(context.Background(), prefix+"/empty.txt", strings.NewReader(""))
	require.NoError(t, err)
	cleanupKeys = append(cleanupKeys, prefix+"/empty.txt")

	_, err = manager.UploadReader(context.Background(), verboseExisting, strings.NewReader("verbose"))
	require.NoError(t, err)
	require.NoError(t, manager.Delete(context.Background(), []string{verboseExisting, prefix + "/verbose-never-existed"}),
		"verbose delete must return both existing and nonexistent keys for reconciliation")
	for _, encodedKey := range encodedKeys {
		_, err = manager.UploadReader(context.Background(), encodedKey, strings.NewReader("encoded"))
		require.NoError(t, err)
	}
	require.NoError(t, manager.Delete(context.Background(), encodedKeys), "live OSS key encoding must round trip through verbose delete")

	require.NoError(t, manager.Delete(context.Background(), []string{key}))
	require.ErrorIs(t, manager.Download(context.Background(), &output, key), ErrKeyNotFound)
}

func TestOSSLiveErrors(t *testing.T) {
	config := ossLiveStaticConfig(t)
	config["accessKey"] = "deliberately-wrong-secret"
	manager, err := NewOSSManager(kitconfig.New(), config, logger.NOP, func() time.Duration { return 30 * time.Second })
	require.NoError(t, err)
	_, err = manager.UploadReader(context.Background(), "rudder-go-kit-test/"+uuid.NewString()+"/auth.txt", strings.NewReader("payload"))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "deliberately-wrong-secret")
}

func TestOSSLiveRole(t *testing.T) {
	manager := newOSSLiveRoleManager(t)
	key := "rudder-go-kit-test/" + uuid.NewString() + "/role.txt"
	t.Cleanup(func() { _ = manager.Delete(context.Background(), []string{key}) })
	_, err := manager.UploadReader(context.Background(), key, strings.NewReader("role payload"))
	require.NoError(t, err)
	listed, err := manager.ListFilesWithPrefix(context.Background(), "", key, 10).Next()
	require.NoError(t, err)
	require.Equal(t, []string{key}, fileInfoKeys(listed))
	var output bytesWriterAt
	require.NoError(t, manager.Download(context.Background(), &output, key))
	require.Equal(t, "role payload", output.String())
	require.NoError(t, manager.Delete(context.Background(), []string{key}))

	wrongConfig := map[string]any{
		"bucketName":    requiredOSSEnv(t, "OSS_TEST_BUCKET"),
		"region":        requiredOSSEnv(t, "OSS_TEST_REGION"),
		"roleBasedAuth": true,
		"iamRoleARN":    requiredOSSEnv(t, "OSS_TEST_ROLE_ARN"),
		"externalID":    "deliberately-wrong-external-id",
	}
	wrongManager, err := NewOSSManager(ossLiveRoleKitConfig(t), wrongConfig, logger.NOP, func() time.Duration { return 30 * time.Second })
	require.NoError(t, err)
	_, err = wrongManager.UploadReader(context.Background(), key, strings.NewReader("must fail"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "NoPermission")
}

func TestOSSLiveRoleRefresh(t *testing.T) {
	if testing.Short() {
		t.Skip("Alibaba OSS role refresh test is intentionally long")
	}
	if os.Getenv("OSS_TEST_ROLE_REFRESH") == "" {
		t.Skip("Alibaba OSS role refresh test requires OSS_TEST_ROLE_REFRESH")
	}
	// Run this opt-in test with go test -timeout 30m; it must pass the 900-second session lifetime.
	const wait = 16 * time.Minute
	manager := newOSSLiveRoleManager(t, 900)
	key := "rudder-go-kit-test/" + uuid.NewString() + "/refresh.txt"
	t.Cleanup(func() { _ = manager.Delete(context.Background(), []string{key}) })
	_, err := manager.UploadReader(context.Background(), key, strings.NewReader("refresh payload"))
	require.NoError(t, err)
	first, err := manager.credentialsProvider.GetCredentials(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, first.SecurityToken)
	t.Logf("waiting %s so credentials-go must refresh the role session", wait)
	time.Sleep(wait)
	refreshed, err := manager.credentialsProvider.GetCredentials(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, first.SecurityToken, refreshed.SecurityToken)
	var output bytesWriterAt
	require.NoError(t, manager.Download(context.Background(), &output, key))
	require.Equal(t, "refresh payload", output.String())
}

func newOSSLiveStaticManager(t *testing.T) *OSSManager {
	t.Helper()
	manager, err := NewOSSManager(kitconfig.New(), ossLiveStaticConfig(t), logger.NOP, func() time.Duration { return 2 * time.Minute })
	require.NoError(t, err)
	return manager
}

func ossLiveStaticConfig(t *testing.T) map[string]any {
	t.Helper()
	config := map[string]any{
		"bucketName":  requiredOSSEnv(t, "OSS_TEST_BUCKET"),
		"region":      requiredOSSEnv(t, "OSS_TEST_REGION"),
		"accessKeyID": requiredOSSEnv(t, "OSS_TEST_ACCESS_KEY_ID"),
		"accessKey":   requiredOSSEnv(t, "OSS_TEST_ACCESS_KEY_SECRET"),
	}
	if endpoint := os.Getenv("OSS_TEST_ENDPOINT"); endpoint != "" {
		config["endPoint"] = endpoint
	}
	return config
}

func newOSSLiveRoleManager(t *testing.T, roleSessionExpiration ...int) *OSSManager {
	t.Helper()
	config := map[string]any{
		"bucketName":    requiredOSSEnv(t, "OSS_TEST_BUCKET"),
		"region":        requiredOSSEnv(t, "OSS_TEST_REGION"),
		"roleBasedAuth": true,
		"iamRoleARN":    requiredOSSEnv(t, "OSS_TEST_ROLE_ARN"),
		"externalID":    requiredOSSEnv(t, "OSS_TEST_EXTERNAL_ID"),
	}
	if endpoint := os.Getenv("OSS_TEST_ENDPOINT"); endpoint != "" {
		config["endPoint"] = endpoint
	}
	conf := ossLiveRoleKitConfig(t)
	if len(roleSessionExpiration) > 0 {
		conf.Set("FileManager.ALIBABA_OSS.roleSessionExpiration", roleSessionExpiration[0])
	}
	manager, err := NewOSSManager(conf, config, logger.NOP, func() time.Duration { return 2 * time.Minute })
	require.NoError(t, err)
	return manager
}

func ossLiveRoleKitConfig(t *testing.T) *kitconfig.Config {
	t.Helper()
	conf := kitconfig.New()
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeyID", requiredOSSEnv(t, "OSS_TEST_CALLER_ACCESS_KEY_ID"))
	conf.Set("FileManager.ALIBABA_OSS.callerAccessKeySecret", requiredOSSEnv(t, "OSS_TEST_CALLER_ACCESS_KEY_SECRET"))
	if stsEndpoint := os.Getenv("OSS_TEST_STS_ENDPOINT"); stsEndpoint != "" {
		conf.Set("FileManager.ALIBABA_OSS.stsEndpoint", stsEndpoint)
	}
	return conf
}

func requiredOSSEnv(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Skip("Alibaba OSS live test requires " + name)
	}
	return value
}

// defaultOSSHTTPClient returns the HTTP client the OSS SDK resolves when none is configured.
func defaultOSSHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	var client oss.HTTPClient
	oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou"), func(o *oss.Options) { client = o.HttpClient })
	httpClient, ok := client.(*http.Client)
	require.True(t, ok, "unexpected OSS default client %T", client)
	return httpClient
}

func TestOSSHTTPClientWithDialer(t *testing.T) {
	sdkDefault := defaultOSSHTTPClient(t)
	defaultSettings := transportSettings{
		TLSSet:              true,
		TLSMinVersion:       tls.VersionTLS12,
		MaxConnsPerHost:     100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     50 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
		// The default transport enables neither a proxy nor HTTP/2.
		ExpectContinueTimeout: time.Second,
	}
	require.Equal(t, defaultSettings, settingsOf(t, sdkDefault.Transport))

	t.Run("nil dialer returns the SDK client", func(t *testing.T) {
		require.Same(t, sdkDefault, ossHTTPClientWithDialer(sdkDefault, nil))
	})

	t.Run("dialer keeps every setting of the SDK client except the dial function", func(t *testing.T) {
		rec := &controlRecorder{}
		got, ok := ossHTTPClientWithDialer(sdkDefault, rec.dialer(nil)).(*http.Client)
		require.True(t, ok)
		require.NotSame(t, sdkDefault, got)
		require.NotSame(t, sdkDefault.Transport, got.Transport)
		require.Equal(t, defaultSettings, settingsOf(t, got.Transport))
		require.Equal(t, sdkDefault.Timeout, got.Timeout)

		// redirects stay disabled
		redirect := got.CheckRedirect
		require.NotNil(t, redirect)
		require.ErrorIs(t, redirect(nil, nil), http.ErrUseLastResponse)

		requireDialsThrough(t, got.Transport.(*http.Transport).DialContext, rec)
	})

	t.Run("an unexpected client fails requests", func(t *testing.T) {
		client := ossHTTPClientWithDialer(ossHTTPClientStub(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("stub client")
		}), &net.Dialer{})
		resp, err := client.Do(httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil))
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.ErrorContains(t, err, "cannot set a dialer")
	})
}

func TestOSSDialContextDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	dial := ossDialContext(&net.Dialer{})
	t.Run("a read on a silent connection times out after the request's read/write timeout", func(t *testing.T) {
		timeout := 50 * time.Millisecond
		ctx := context.WithValue(context.Background(), "OpReadWriteTimeout", &timeout) // nolint:staticcheck // the OSS SDK reads this string key
		conn, err := dial(ctx, "tcp", ln.Addr().String())
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		_, err = conn.Read(make([]byte, 1))
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout())
	})

	t.Run("reads that each arrive within the timeout keep the connection alive past it", func(t *testing.T) {
		const (
			timeout = 300 * time.Millisecond
			pause   = 100 * time.Millisecond
			pieces  = 6 // pieces*pause is twice the timeout
		)
		slow, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = slow.Close() })
		go func() {
			conn, err := slow.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			for range pieces {
				time.Sleep(pause)
				if _, err := conn.Write([]byte("x")); err != nil {
					return
				}
			}
		}()

		readWriteTimeout := timeout
		ctx := context.WithValue(context.Background(), "OpReadWriteTimeout", &readWriteTimeout) // nolint:staticcheck // the OSS SDK reads this string key
		conn, err := dial(ctx, "tcp", slow.Addr().String())
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()

		start := time.Now()
		buf := make([]byte, pieces)
		_, err = io.ReadFull(conn, buf)
		require.NoError(t, err)
		require.Greater(t, time.Since(start), timeout, "the read must outlast the timeout for the test to prove anything")
	})

	t.Run("the connection carries a deadline when the request sets none", func(t *testing.T) {
		conn, err := dial(context.Background(), "tcp", ln.Addr().String())
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		require.Equal(t, osstransport.DefaultReadWriteTimeout, conn.(*ossDeadlineConn).timeout)
	})
}

func TestOSSManagerDialer(t *testing.T) {
	newManager := func(t *testing.T, fake *ossFakeServer, d *net.Dialer) *OSSManager {
		t.Helper()
		manager, err := newOSSManager(kitconfig.New(), testOSSConfig(fake), logger.NOP, func() time.Duration { return 10 * time.Second },
			ossManagerOptions{allowInsecureEndpoint: true, dialer: d})
		require.NoError(t, err)
		return manager
	}

	t.Run("a refusing dialer fails operations", func(t *testing.T) {
		fake := newOSSFakeServer(t)
		rec := &controlRecorder{}
		refused := errors.New("dial refused by test")
		manager := newManager(t, fake, rec.dialer(refused))

		_, err := manager.UploadReader(context.Background(), "refused.txt", strings.NewReader("payload"))
		require.ErrorContains(t, err, refused.Error())
		require.Equal(t, []string{fake.server.Listener.Addr().String()}, lo.Uniq(rec.dialed()))
		require.Empty(t, fake.objects)
	})

	t.Run("an allowing dialer carries every operation", func(t *testing.T) {
		fake := newOSSFakeServer(t)
		rec := &controlRecorder{}
		manager := newManager(t, fake, rec.dialer(nil))

		uploaded, err := manager.UploadReader(context.Background(), "allowed.txt", strings.NewReader("payload"))
		require.NoError(t, err)
		require.Equal(t, []byte("payload"), fake.objects[uploaded.ObjectName])

		files, err := manager.ListFilesWithPrefix(context.Background(), "", "allowed", 10).Next()
		require.NoError(t, err)
		require.Len(t, files, 1)

		require.NotEmpty(t, rec.dialed())
		require.Equal(t, []string{fake.server.Listener.Addr().String()}, lo.Uniq(rec.dialed()))
	})

	t.Run("New hands Settings.Dialer to the ALIBABA_OSS manager", func(t *testing.T) {
		config := productionOSSConfig()
		config["endPoint"] = "https://oss-cn-hangzhou.aliyuncs.com"
		// The endpoint name is resolved through the dialer's resolver, so a resolver that refuses
		// makes the dialer, not the network, the one that fails the request.
		refused := errors.New("resolver refused by test")
		d := &net.Dialer{Resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(context.Context, string, string) (net.Conn, error) {
				return nil, refused
			},
		}}

		manager, err := New(&Settings{Provider: "ALIBABA_OSS", Config: config, Logger: logger.NOP, Conf: kitconfig.New(), Dialer: d})
		require.NoError(t, err)
		require.Same(t, d, manager.(*OSSManager).dialer)

		_, err = manager.UploadReader(context.Background(), "refused.txt", strings.NewReader("payload"))
		require.ErrorContains(t, err, refused.Error())
	})

	t.Run("without a dialer the manager keeps the SDK client", func(t *testing.T) {
		fake := newOSSFakeServer(t)
		manager := newManager(t, fake, nil)
		require.Nil(t, manager.dialer)
		_, err := manager.UploadReader(context.Background(), "plain.txt", strings.NewReader("payload"))
		require.NoError(t, err)
	})
}
