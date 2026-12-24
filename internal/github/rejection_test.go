package github

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type answer int

func (a answer) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(a), Body: http.NoBody}, nil
}

func TestRecordRejection(t *testing.T) {
	for name, tc := range map[string]struct {
		url      string
		status   int
		rejected bool
	}{
		"401 of the API":          {"https://api.github.com/user", http.StatusUnauthorized, true},
		"403 of the API":          {"https://api.github.com/user", http.StatusForbidden, false},
		"401 of a storage host":   {"https://logs.example.com/blob", http.StatusUnauthorized, false},
		"a request that succeeds": {"https://api.github.com/user", http.StatusOK, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, rejection := ContextWithTokenRejection(t.Context())
			_, err := recordRejection{base: answer(tc.status), rejection: rejection}.RoundTrip(httptest.NewRequest(http.MethodGet, tc.url, nil))
			require.NoError(t, err)
			require.Equal(t, tc.rejected, rejection.Rejected())
		})
	}
}
