package s3

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The vectors below are AWS's published Signature Version 4 test suite
// (aws-sig-v4-test-suite, as vendored in awslabs/aws-c-auth under
// tests/aws-signing-test-suite/v4) plus the worked S3 examples from the
// "Signature Calculations for the Authorization Header" S3 API docs.

var suiteCreds = Credentials{
	AccessKeyID:     "AKIDEXAMPLE",
	SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
}

var suiteTime = time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)

func TestSignV4_AWSTestSuite(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		url         string
		headers     map[string]string
		payloadHash string
		want        string
	}{
		{
			name:        "get-vanilla",
			method:      http.MethodGet,
			url:         "https://example.amazonaws.com/",
			payloadHash: emptyPayloadHash,
			want:        "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31",
		},
		{
			name:        "get-vanilla-query-order-key-case",
			method:      http.MethodGet,
			url:         "https://example.amazonaws.com/?Param2=value2&Param1=value1",
			payloadHash: emptyPayloadHash,
			want:        "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500",
		},
		{
			name:        "get-vanilla-utf8-query",
			method:      http.MethodGet,
			url:         "https://example.amazonaws.com/?\u1234=bar",
			payloadHash: emptyPayloadHash,
			want:        "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=2cdec8eed098649ff3a119c94853b13c643bcf08f8b0a1d91e12c9027818dd04",
		},
		{
			name:   "post-x-www-form-urlencoded",
			method: http.MethodPost,
			url:    "https://example.amazonaws.com/",
			headers: map[string]string{
				"Content-Type":         "application/x-www-form-urlencoded",
				"Content-Length":       "13",
				"X-Amz-Content-Sha256": "9095672bbd1f56dfc5b65f3e153adc8731a4a654192329106275f4c7b24d0b6e",
			},
			payloadHash: "9095672bbd1f56dfc5b65f3e153adc8731a4a654192329106275f4c7b24d0b6e",
			want:        "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=content-length;content-type;host;x-amz-content-sha256;x-amz-date, Signature=d3875051da38690788ef43de4db0d8f280229d82040bfac253562e56c3f20e0b",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			signV4(req, tc.payloadHash, suiteCreds, "us-east-1", "service", suiteTime)
			if got := req.Header.Get("X-Amz-Date"); got != "20150830T123600Z" {
				t.Errorf("X-Amz-Date = %q", got)
			}
			if got := req.Header.Get("Authorization"); got != tc.want {
				t.Errorf("Authorization mismatch\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

var s3DocCreds = Credentials{
	AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
	SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
}

func TestSignV4_S3DocExamples(t *testing.T) {
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		url     string
		headers map[string]string
		want    string
	}{
		{
			name:    "get-object-with-range",
			url:     "https://examplebucket.s3.amazonaws.com/test.txt",
			headers: map[string]string{"Range": "bytes=0-9"},
			want:    "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41",
		},
		{
			name: "list-objects",
			url:  "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J",
			want: "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			req.Header.Set("X-Amz-Content-Sha256", emptyPayloadHash)
			signV4(req, emptyPayloadHash, s3DocCreds, "us-east-1", "s3", at)
			auth := req.Header.Get("Authorization")
			if !strings.HasSuffix(auth, "Signature="+tc.want) {
				t.Errorf("Authorization = %s, want signature %s", auth, tc.want)
			}
		})
	}
}

func TestURIEncode(t *testing.T) {
	cases := map[string]string{
		"logs/2026-01-02T03/chunk_000.col": "logs%2F2026-01-02T03%2Fchunk_000.col",
		"a b+c~d":                          "a%20b%2Bc~d",
		"\u00e9":                           "%C3%A9",
	}
	for in, want := range cases {
		if got := uriEncode(in); got != want {
			t.Errorf("uriEncode(%q) = %q, want %q", in, got, want)
		}
	}
}
