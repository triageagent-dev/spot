package agyspot

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
)

// BridgeArg is the first argument of this program when it is started as a bridge.
const BridgeArg = "mcp-bridge"

// Bridge is an MCP server on in and out that passes every message on to the one
// at url. zerostack ends a request to a server over HTTP after 8 seconds, whatever
// its settings say, and a function of the caller or a search can take longer; one
// it starts itself has the time its settings give.
func Bridge(url string, in io.Reader, out io.Writer) error {
	var mu sync.Mutex
	var wg sync.WaitGroup
	defer wg.Wait()
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if msg := bytes.TrimSpace(line); len(msg) > 0 {
			wg.Add(1)
			pass := func() {
				defer wg.Done()
				if answer := forward(url, msg); len(answer) > 0 {
					mu.Lock()
					defer mu.Unlock()
					_, _ = out.Write(append(answer, '\n'))
				}
			}
			if bytes.Contains(msg, []byte(`"tools/call"`)) {
				go pass() // calls of one step run beside each other
			} else {
				pass()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// forward returns the answer as one line, nil when there is none: then the caller's
// own limit ends the call.
func forward(url string, msg []byte) []byte {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(msg))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxRequest))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var last []byte
		for l := range bytes.Lines(b) {
			if d, ok := bytes.CutPrefix(l, []byte("data:")); ok {
				last = bytes.TrimSpace(d)
			}
		}
		b = last
	}
	return bytes.ReplaceAll(bytes.TrimSpace(b), []byte("\n"), nil)
}
