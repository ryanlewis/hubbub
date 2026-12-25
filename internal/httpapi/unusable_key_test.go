package httpapi

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The warning says that a key can never match. What a request can carry is up to the
// HTTP server, so it is asked, for each character at the start, in the middle and at
// the end of a key.
func TestKeysWarnedOfAreThoseNoRequestCanUse(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	keys, file := map[string]string{}, strings.Builder{}
	chars := []rune{0xa0, 0xad, 'é', 0x1680, 0x2003, 0x200b, 0x2028, 0x202f, 0x3000, 0xfeff, '🔔'}
	for c := range rune(0xa0) {
		chars = append(chars, c)
	}
	for _, c := range chars {
		for i, format := range []string{"%c%s", "nh_%c%s", "%[2]s%[1]c"} {
			id := fmt.Sprintf("c%x-%d", c, i)
			keys[id] = fmt.Sprintf(format, c, "nh_"+id+"_0123456789")
			fmt.Fprintf(&file, "[%s]\nkey = \"", id)
			for _, r := range keys[id] {
				fmt.Fprintf(&file, `\U%08x`, r)
			}
			file.WriteString("\"\nchannels = []\nrecent = true\n")
		}
	}
	s := newTestServerWithKeys(t, t.TempDir(), "http://127.0.0.1:0", "", file.String())
	srv := httptest.NewServer(s.PublicMux())
	defer srv.Close()

	for id, key := range keys {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(conn, "GET /v1/recent HTTP/1.1\r\nHost: hub\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n", key)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		conn.Close()
		if err != nil {
			t.Fatalf("%q: %v", key, err)
		}
		works, warned := resp.StatusCode == http.StatusOK, strings.Contains(logs.String(), " caller="+id+" ")
		if works == warned {
			t.Errorf("%q: answered %d, warned of: %v", key, resp.StatusCode, warned)
		}
	}
}
