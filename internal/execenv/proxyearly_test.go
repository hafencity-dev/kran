package execenv

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An engine that answers before it read the whole body (an early error)
// and closes makes the proxy's write of the rest fail; the client still gets
// the engine's answer, not an EOF (review of 1c278f1, R2-2).
func TestTheProxyPassesOnAnEarlyAnswerOfTheEngine(t *testing.T) {
	dir := t.TempDir()
	engSock := filepath.Join(dir, "engine.sock")
	eln, err := net.Listen("unix", engSock)
	if err != nil {
		t.Fatal(err)
	}
	defer eln.Close()
	go func() {
		for {
			c, err := eln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				body := `{"message":"client version 1.99 is too new. Maximum supported API version is 1.47"}`
				fmt.Fprintf(c, "HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			}(c)
		}
	}()
	sock := filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveDockerProxyRec(ln, engSock, nil, 0, "j-early", "", "", nil)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const size = 16 << 20 // well past the sockets' buffers
	fmt.Fprintf(c, "POST /v1.99/images/load HTTP/1.1\r\nHost: docker\r\nContent-Type: application/x-tar\r\nContent-Length: %d\r\n\r\n", size)
	go func() { c.Write(make([]byte, size)) }() // fails once the proxy gave up
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("the client got no answer: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 || !strings.Contains(string(b), "client version 1.99 is too new") {
		t.Fatalf("answer %d %q", resp.StatusCode, b)
	}
}
