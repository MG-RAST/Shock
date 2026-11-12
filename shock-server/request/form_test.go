package request

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// formRequest builds a multipart POST request with the given non-file fields, in order.
func formRequest(t *testing.T, fields [][2]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest("POST", "/node", &body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestParseMultipartFormValues(t *testing.T) {
	for _, size := range []int{0, 1, 4 * 1024, 4*1024 + 1, 32*1024 + 1, 100 * 1024, MaxFormValueBytes} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			value := strings.Repeat("0123456789abcdef", size/16+1)[:size]
			params, files, err := ParseMultipartForm(formRequest(t, [][2]string{
				{"tags", "b"}, {"attributes_str", value}, {"format", "a"},
			}))
			if !assert.NoError(t, err) {
				return
			}
			assert.Empty(t, files)
			assert.Len(t, params, 3)
			got, ok := params["attributes_str"]
			assert.True(t, ok)
			assert.Equal(t, len(value), len(got))
			assert.True(t, value == got, "value differs")
			assert.Equal(t, "b", params["tags"])
			assert.Equal(t, "a", params["format"])
		})
	}
}

func TestParseMultipartFormEmptyValues(t *testing.T) {
	params, _, err := ParseMultipartForm(formRequest(t, [][2]string{
		{"expiration", ""}, {"tags", "x"}, {"remove_expiration", ""},
	}))
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"expiration": "", "tags": "x", "remove_expiration": ""}, params)
}

func TestParseMultipartFormValueTooLarge(t *testing.T) {
	value := strings.Repeat("x", MaxFormValueBytes+1)
	params, _, err := ParseMultipartForm(formRequest(t, [][2]string{{"attributes_str", value}}))
	assert.Nil(t, params)
	if assert.Error(t, err) {
		assert.Equal(t, fmt.Sprintf("param attributes_str is larger than the limit of %d bytes", MaxFormValueBytes), err.Error())
	}
}
