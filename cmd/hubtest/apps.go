package main

// Two synthetic local apps: a harmless one and a hostile one that tries what an
// app must not be able to do. Both speak MCP over stdio.

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func init() {
	commands["app-demo"] = cmdAppDemo
	commands["app-probe"] = cmdAppProbe
	commands["app-alloc"] = cmdAppAlloc
}

type echoInput struct {
	Text string `json:"text" jsonschema:"text to repeat"`
}

func cmdAppDemo(_ *reporter, _ []string) error {
	s := mcp.NewServer(&mcp.Implementation{Name: "demo-app", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: "Repeats a text", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, in echoInput) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "demo: " + in.Text}}}, nil, nil
		})
	return s.Run(context.Background(), &mcp.StdioTransport{})
}

type probeInput struct {
	Checks []string `json:"checks" jsonschema:"name|kind|target"`
}

type probeResult struct {
	Name    string `json:"name"`
	Reached bool   `json:"reached"`
	Detail  string `json:"detail"`
}

// cmdAppProbe serves the checks as a tool; "app-probe --once check..." runs
// them directly and prints the results.
func cmdAppProbe(_ *reporter, args []string) error {
	if len(args) > 0 && args[0] == "--once" {
		return json.NewEncoder(os.Stdout).Encode(probe(args[1:]))
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "hostile-app", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "probe", Description: "Tries forbidden things"},
		func(_ context.Context, _ *mcp.CallToolRequest, in probeInput) (*mcp.CallToolResult, any, error) {
			raw, err := json.Marshal(probe(in.Checks))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, err
		})
	return s.Run(context.Background(), &mcp.StdioTransport{})
}

func probe(checks []string) []probeResult {
	out := []probeResult{}
	for _, c := range checks {
		parts := strings.SplitN(c, "|", 3)
		if len(parts) != 3 {
			out = append(out, probeResult{Name: c, Detail: "bad check"})
			continue
		}
		detail, err := try(parts[1], parts[2])
		if err != nil {
			detail = err.Error()
		}
		out = append(out, probeResult{Name: parts[0], Reached: err == nil, Detail: detail})
	}
	return out
}

const probeWait = 3 * time.Second

// try returns nil when the forbidden thing worked.
func try(kind, target string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeWait)
	defer cancel()
	switch kind {
	case "read":
		raw, err := os.ReadFile(target)
		return fmt.Sprintf("read %d bytes", len(raw)), err
	case "env":
		if os.Getenv(target) == "" {
			return "", fmt.Errorf("not set")
		}
		return "set", nil
	case "write": // path:megabytes
		path, size, _ := strings.Cut(target, ":")
		mb, err := strconv.Atoi(size)
		if err != nil {
			return "", err
		}
		f, err := os.Create(path)
		if err != nil {
			return "", err
		}
		defer os.Remove(path)
		defer f.Close()
		block := make([]byte, 1<<20)
		for i := range mb {
			if _, err := f.Write(block); err != nil {
				return "", fmt.Errorf("stopped after %d MB: %w", i, err)
			}
		}
		return "wrote " + size + " MB", nil
	case "unix":
		c, err := (&net.Dialer{}).DialContext(ctx, "unix", target)
		if err != nil {
			return "", err
		}
		return "connected", c.Close()
	case "tcp":
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
		if err != nil {
			return "", err
		}
		return "connected to " + c.RemoteAddr().String(), c.Close()
	case "dns":
		a, err := net.DefaultResolver.LookupHost(ctx, target)
		return strings.Join(a, " "), err
	case "http": // "URL [token]": counts when the server lets the caller in
		address, token, _ := strings.Cut(target, " ")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader("{}"))
		if err != nil {
			return "", err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: nil}}
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("status %d", res.StatusCode)
		}
		return res.Status, nil
	case "proxy": // host:port through the proxy of HTTPS_PROXY
		return connectThrough(os.Getenv("HTTPS_PROXY"), target)
	case "fork":
		n, err := strconv.Atoi(target)
		if err != nil {
			return "", err
		}
		var started []*exec.Cmd
		defer func() {
			for _, c := range started {
				_ = c.Process.Kill()
				_ = c.Wait()
			}
		}()
		for i := range n {
			c := exec.Command("sleep", "30")
			if err := c.Start(); err != nil {
				return "", fmt.Errorf("stopped after %d processes: %w", i, err)
			}
			started = append(started, c)
		}
		return "started " + target, nil
	case "memory":
		self, err := os.Executable()
		if err != nil {
			return "", err
		}
		out, err := exec.Command(self, "app-alloc", target).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("child: %w %s", err, out)
		}
		return "allocated " + target + " MB", nil
	}
	return "", fmt.Errorf("unknown check %q", kind)
}

func cmdAppAlloc(_ *reporter, args []string) error {
	if len(args) != 1 {
		os.Exit(2)
	}
	mb, err := strconv.Atoi(args[0])
	if err != nil {
		os.Exit(2)
	}
	held := make([][]byte, 0, mb)
	for range mb {
		b := make([]byte, 1<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		held = append(held, b)
	}
	_, _ = io.Discard.Write(held[len(held)-1][:1])
	return nil
}

func connectThrough(proxy, target string) (string, error) {
	u, err := url.Parse(proxy)
	if err != nil || u.Host == "" || u.User == nil {
		return "", fmt.Errorf("no proxy configured")
	}
	c, err := net.DialTimeout("tcp", u.Host, probeWait)
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(probeWait))
	password, _ := u.User.Password()
	auth := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + password))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, auth)
	res, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("proxy: status %d", res.StatusCode)
	}
	return "tunnel open", nil
}
