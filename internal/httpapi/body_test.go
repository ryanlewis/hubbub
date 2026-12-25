package httpapi

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A body that stops coming is the caller's to look into, so the answer says that and
// nothing about the connection.
func TestABodyThatDoesNotArriveIsNamedPlainly(t *testing.T) {
	s := newTestServer(t, "http://127.0.0.1:0", "")
	srv := httptest.NewUnstartedServer(s.PublicMux())
	srv.Config.ReadTimeout = 200 * time.Millisecond
	srv.Start()
	defer srv.Close()

	for _, tc := range []struct{ name, sent string }{
		{"nothing", ``},
		{"half an object", `{"title":"a","mess`},
		{"an object and no end", `{"title":"a","message":"b"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST /v1/notify HTTP/1.1\r\nHost: hub\r\nAuthorization: Bearer %s\r\nContent-Length: 100\r\n\r\n%s", devKey, tc.sent)
			res, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			if want := `{"error":"the request body did not arrive complete"}`; res.StatusCode != http.StatusBadRequest || strings.TrimSpace(string(body)) != want {
				t.Errorf("%d %s, want 400 %s", res.StatusCode, body, want)
			}
		})
	}
}
