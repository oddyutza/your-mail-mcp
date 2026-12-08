//go:build live

package main

// The live test runs the shipped container against a real IMAP server and
// drives every tool through the real OAuth flow and MCP transport. It exists
// because the class of defect it catches is invisible to the rest of the
// suite: the container's mbsync is older than the host's, the sync is a real
// IMAP conversation, and the tools read mail that arrived through the whole
// pipeline rather than files a test wrote.
//
// Run with:  go test -tags live -run TestLive -v -timeout 15m
// Needs Docker. Everything is isolated under the compose project "ymm-live"
// and torn down afterwards, including volumes.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	liveBase = "http://127.0.0.1:18080"
	liveSMTP = "127.0.0.1:13025"
	liveIMAP = "127.0.0.1:13143"
	livePass = "live-test-passphrase"
)

func liveCompose(t *testing.T, args ...string) {
	t.Helper()
	full := append([]string{"compose", "-p", "ymm-live", "-f", "testdata/live/compose.live.yaml"}, args...)
	cmd := exec.Command("docker", full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(full, " "), err, out)
	}
}

// liveComposeOutput is liveCompose for the calls whose output is the assertion.
func liveComposeOutput(t *testing.T, args ...string) string {
	t.Helper()
	full := append([]string{"compose", "-p", "ymm-live", "-f", "testdata/live/compose.live.yaml"}, args...)
	out, err := exec.Command("docker", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(full, " "), err, out)
	}
	return string(out)
}

func seed(t *testing.T, id, from, subject, body string, html bool) {
	t.Helper()
	mime := ""
	if html {
		mime = "MIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n"
	}
	msg := fmt.Sprintf("From: %s\r\nTo: tester\r\nSubject: %s\r\nMessage-ID: <%s>\r\nDate: %s\r\n%s\r\n%s\r\n",
		from, subject, id, time.Now().UTC().Format(time.RFC1123Z), mime, body)
	seedRaw(t, from, msg)
}

// seedRaw delivers a complete message, headers included, to the tester's
// inbox over SMTP.
func seedRaw(t *testing.T, from, msg string) {
	t.Helper()
	// The fixture is isolated on loopback and uses synthetic mail only.
	// GreenMail advertises STARTTLS with a self-signed certificate that
	// has no IP SAN. Use explicit SMTP commands on the plain fixture port
	// instead of SendMail's opportunistic STARTTLS. No product TLS code
	// or certificate validation is changed.
	conn, err := net.DialTimeout("tcp", liveSMTP, 5*time.Second)
	if err != nil { t.Fatalf("seeding from %s: %v", from, err) }
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(15*time.Second)); err != nil { t.Fatal(err) }
	c, err := smtp.NewClient(conn, "127.0.0.1")
	if err != nil { t.Fatal(err) }
	defer c.Close()
	if err = c.Mail(from); err != nil { t.Fatal(err) }
	if err = c.Rcpt("tester"); err != nil { t.Fatal(err) }
	w, err := c.Data()
	if err != nil { t.Fatal(err) }
	if _, err = io.WriteString(w, msg); err != nil { t.Fatal(err) }
	if err = w.Close(); err != nil { t.Fatal(err) }
	if err = c.Quit(); err != nil { t.Fatal(err) }
}

// onGreenMail runs fn in a logged-in IMAP session on the test server. The
// server itself only ever issues LIST; the test needs the rest of IMAP to
// stage what a user does in webmail, such as creating or deleting a folder.
func onGreenMail(fn func(c *imapclient.Client) error) error {
	c, err := imapclient.DialInsecure(liveIMAP, nil)
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.Close()
	if err := c.Login("tester", "secret").Wait(); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	if err := fn(c); err != nil {
		return err
	}
	return c.Logout().Wait()
}

// mcpOverStdin starts cmd, sends the MCP handshake and a tools/list on its
// stdin, holds the pipe open long enough for Docker to attach it, and
// returns everything the process wrote to stdout.
func mcpOverStdin(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	var out bytes.Buffer
	cmd.Stdout = &out
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(in, strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"live","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n")+"\n")
	// Docker attaches stdin asynchronously, so a pipe that closes the instant
	// the lines are written can take the reply with it. Hold it open.
	time.Sleep(time.Second)
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(cmd.Args, " "), err, out.String())
	}
	return out.String()
}

// liveToken walks the real DCR flow against the running container.
func liveToken(t *testing.T) string {
	t.Helper()
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := nr.Post(liveBase+"/register", "application/json",
		strings.NewReader(`{"client_name":"live-test","redirect_uris":["http://localhost/callback"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	decodeJSONBody(t, resp, &reg)

	form := url.Values{
		"response_type": {"code"}, "client_id": {reg.ClientID},
		"redirect_uri":          {"http://localhost:7777/callback"},
		"code_challenge":        {challengeFor(verifier)},
		"code_challenge_method": {"S256"},
		"passphrase":            {livePass},
	}
	resp, err = nr.PostForm(liveBase+"/authorize", form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("authorize did not yield a code: status %d location %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp, err = nr.PostForm(liveBase+"/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"client_id":     {reg.ClientID},
		"redirect_uri":  {"http://localhost:7777/callback"},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	decodeJSONBody(t, resp, &tok)
	if tok.AccessToken == "" {
		t.Fatal("no access token")
	}
	return tok.AccessToken
}

func TestLive(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	t.Cleanup(func() {
		if t.Failed() {
			// Teardown destroys the evidence, so capture it first.
			out, _ := exec.Command("docker", "compose", "-p", "ymm-live",
				"-f", "testdata/live/compose.live.yaml",
				"logs", "--tail", "40").CombinedOutput()
			t.Logf("stack logs before teardown:\n%s", out)
		}
		liveCompose(t, "down", "-v")
	})

	// Start and probe the fixture before the MCP daemon's first sync.
	liveCompose(t, "up", "-d", "greenmail")
	deadline := time.Now().Add(3 * time.Minute)
	for {
		c, err := smtp.Dial(liveSMTP)
		if err == nil {
			c.Close()
			if err := onGreenMail(func(*imapclient.Client) error { return nil }); err == nil { break }
		}
		if time.Now().After(deadline) {
			t.Fatal("GreenMail SMTP/IMAP never became ready")
		}
		time.Sleep(2 * time.Second)
	}
	liveCompose(t, "up", "-d", "--build", "your-mail-mcp")
	deadline = time.Now().Add(3 * time.Minute)
	for {
		resp, err := http.Get(liveBase + "/.well-known/oauth-authorization-server")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 { break }
		}
		if time.Now().After(deadline) {
			t.Fatal("server never became ready")
		}
		time.Sleep(2 * time.Second)
	}

	seed(t, "live0@example.com", "alice@example.com", "Thursday lunch?", "Are you free Thursday around one?", false)
	seed(t, "live1@example.com", "bank@example.com", "Your statement is ready", "Your August statement is available.", false)
	seed(t, "live2@example.com", "carol@example.com", "Re: deployment window", "Let's deploy Friday morning instead.", false)
	seed(t, "live3@example.com", "news@example.com", "HTML only digest",
		"<html><body><h1>Meeting moved</h1><p>Now <b>3pm</b> on Thursday.</p></body></html>", true)

	ctx := context.Background()
	token := liveToken(t)
	hc := &http.Client{Transport: bearerRoundTripper{token: token, base: http.DefaultTransport}}
	client := mcp.NewClient(&mcp.Implementation{Name: "live-test", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: liveBase + "/mcp", HTTPClient: hc}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	call := func(tool string, args map[string]any) string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		out := resultText(t, res)
		if res.IsError {
			t.Fatalf("%s: MCP tool error: %s", tool, out)
		}
		if !strings.HasPrefix(out, untrustedOpen) || !strings.Contains(out, untrustedClose) {
			t.Fatalf("%s: response is not wrapped in the untrusted-content markers: %s", tool, out)
		}
		return out
	}

	// The listener can answer before Notmuch has created its database.
	// An MCP tool error during this readiness probe is not email content.
	// Once the full mirror and all four messages exist, normal calls below
	// still require success and the actual untrusted-content delimiters.
	deadline = time.Now().Add(3 * time.Minute)
	var lastProbe string
	for {
		st := call("status", nil)
		if strings.Contains(st, "full mirror: complete") {
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name:"count", Arguments:map[string]any{"query":"*"}})
			if err != nil { lastProbe = err.Error() } else {
				lastProbe = resultText(t, res)
				if !res.IsError {
					if !strings.HasPrefix(lastProbe, untrustedOpen) || !strings.Contains(lastProbe, untrustedClose) {
						t.Fatalf("successful count lacks untrusted-content markers: %s", lastProbe)
					}
					if strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(lastProbe,untrustedOpen),untrustedClose))=="4" { break }
				}
			}
		} else { lastProbe = st }
		if time.Now().After(deadline) {
			t.Fatalf("seeded mail never arrived through sync and index: %s", lastProbe)
		}
		time.Sleep(2 * time.Second)
	}
	if out:=call("count",map[string]any{"query":"*"});strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(out,untrustedOpen),untrustedClose))!="4" {
		t.Fatalf("unexpected count after readiness: %s",out)
	}

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 15 {
		t.Errorf("tool count = %d, want 15", len(tools.Tools))
	}

	if out := call("search", map[string]any{"query": "deployment"}); !strings.Contains(out, "deployment window") {
		t.Errorf("search did not find the seeded thread: %s", out)
	}
	if out := call("search", map[string]any{"query": "*", "account": "testbox"}); !strings.Contains(out, "Thursday lunch?") {
		t.Errorf("account-scoped search missed a message: %s", out)
	}
	if out := call("ids", map[string]any{"query": "from:carol@example.com"}); !strings.Contains(out, "live2@example.com") {
		t.Errorf("ids did not return the message id: %s", out)
	}
	if out := call("files", map[string]any{"query": "from:carol@example.com"}); !strings.Contains(out, "testbox/INBOX") {
		t.Errorf("files did not return a maildir path: %s", out)
	}
	if out := call("show", map[string]any{"id": "live2@example.com"}); !strings.Contains(out, "Friday morning") {
		t.Errorf("show did not return the body: %s", out)
	}
	if out := call("thread", map[string]any{"id": "live2@example.com"}); !strings.Contains(out, "deployment window") {
		t.Errorf("thread did not return the thread: %s", out)
	}

	// The C1 regression, through the entire real pipeline: an HTML-only
	// message must come back readable, with no raw markup.
	if out := call("text", map[string]any{"id": "live3@example.com"}); !strings.Contains(out, "Meeting moved") ||
		strings.Contains(out, "<html") {
		t.Errorf("text did not render the HTML-only message: %s", out)
	}

	out := call("folders", nil)
	for _, want := range []string{"testbox/INBOX", "last sync", "excluded from search: testbox/Spam"} {
		if !strings.Contains(out, want) {
			t.Errorf("folders output is missing %q:\n%s", want, out)
		}
	}

	// refresh: seed one more message, ask for a sync now, and require the
	// message to become searchable. The count in refresh's own reply is not
	// asserted, because the 5s ticker can legitimately win the race.
	seed(t, "fresh1@example.com", "dave@example.com", "One more thing", "Fresh message for refresh.", false)
	call("refresh", map[string]any{"account": "testbox"})
	for {
		if strings.Contains(call("search", map[string]any{"query": "from:dave@example.com"}), "One more thing") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refreshed message never appeared")
		}
		time.Sleep(2 * time.Second)
	}

	// A folder that vanishes from the server must not fail every later pass
	// of its account, and its local copy must stay searchable (#18).
	gone := "From: frank@example.com\r\nTo: tester\r\nSubject: filed away\r\nMessage-ID: <gone1@example.com>\r\n" +
		"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n\r\nThis folder is about to go.\r\n"
	err = onGreenMail(func(c *imapclient.Client) error {
		if err := c.Create("Gone", nil).Wait(); err != nil {
			return err
		}
		cmd := c.Append("Gone", int64(len(gone)), nil)
		if _, err := cmd.Write([]byte(gone)); err != nil {
			return err
		}
		if err := cmd.Close(); err != nil {
			return err
		}
		_, err := cmd.Wait()
		return err
	})
	if err != nil {
		t.Fatalf("staging a folder on the test server: %v", err)
	}
	folderDeadline := time.Now().Add(time.Minute)
	for !strings.Contains(call("count", map[string]any{"query": "id:gone1@example.com"}), "1") {
		if time.Now().After(folderDeadline) {
			t.Fatal("the message in the new folder never arrived")
		}
		time.Sleep(2 * time.Second)
	}
	// Renamed rather than deleted: to mbsync both make the old folder vanish
	// from the server, and GreenMail 2.1 drops the connection that deletes a
	// folder mbsync has selected before (a NullPointerException in its
	// session cleanup).
	if err := onGreenMail(func(c *imapclient.Client) error { return c.Rename("Gone", "Renamed", nil).Wait() }); err != nil {
		t.Fatalf("renaming the folder on the test server: %v", err)
	}
	deleted := time.Now()
	folderDeadline = deleted.Add(time.Minute)
	lastSync := regexp.MustCompile(`last successful sync: (\S+)`)
	for {
		out := call("status", nil)
		if strings.Contains(out, "cannot be opened anymore") {
			t.Fatalf("the deleted folder fails the account's sync:\n%s", out)
		}
		// A full ticker interval after the deletion, so the pass that
		// set it started after the folder was gone.
		if m := lastSync.FindStringSubmatch(out); m != nil && !strings.Contains(out, "last error") {
			if at, err := time.Parse(time.RFC3339, m[1]); err == nil && at.After(deleted.Add(5*time.Second)) {
				break
			}
		}
		if time.Now().After(folderDeadline) {
			t.Fatalf("no clean pass after the folder was deleted:\n%s", out)
		}
		time.Sleep(2 * time.Second)
	}
	if out := call("files", map[string]any{"query": "id:gone1@example.com"}); !strings.Contains(out, "testbox/Gone/") {
		t.Errorf("the vanished folder's local copy is gone: %s", out)
	}

	// The recent channel is its own mbsync invocation into its own store, and
	// MaxMessages there has only ever been read about, never run against a
	// server. The store is deleted once full covers it, so its contents can
	// no longer prove the invocation worked; the "recent: ok" log line is
	// that proof now, and the store being gone proves the deletion ran
	// against the real container. Looped, because the pass that satisfies
	// both may still be finishing.
	for {
		logs := liveComposeOutput(t, "logs", "your-mail-mcp")
		ls := liveComposeOutput(t, "exec", "-T", "your-mail-mcp", "ls", "/mail")
		if strings.Contains(logs, "recent: ok") && !strings.Contains(ls, "testbox-recent") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no recent-channel success with a deleted store; logs:\n%s\nls /mail:\n%s", logs, ls)
		}
		time.Sleep(2 * time.Second)
	}

	// attachment, end to end and past the inline cap: the part comes back
	// as a signed link, and the link serves the bytes intact.
	pdf := bytes.Repeat([]byte("%PDF-1.4\n"), attachmentCap/9+1)
	seedRaw(t, "erin@example.com", "From: erin@example.com\r\nTo: tester\r\nSubject: big attachment\r\n"+
		"Message-ID: <big-live@example.com>\r\nDate: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n"+
		"--B\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=big.pdf\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(pdf)+"\r\n--B--\r\n")
	call("refresh", map[string]any{"account": "testbox"})
	for {
		if strings.Contains(call("search", map[string]any{"query": "from:erin@example.com"}), "big attachment") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the attachment message never appeared")
		}
		time.Sleep(2 * time.Second)
	}
	reply := call("attachment", map[string]any{"id": "big-live@example.com", "part": 2})
	link := regexp.MustCompile(`https?://\S+/attachment/\S+`).FindString(reply)
	if link == "" {
		t.Fatalf("attachment reply carries no link:\n%s", reply)
	}
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d %v", link, resp.StatusCode, err)
	}
	if sha256.Sum256(body) != sha256.Sum256(pdf) {
		t.Fatalf("downloaded %d bytes, want the %d-byte part intact", len(body), len(pdf))
	}

	// Exercise the actual shipped Poppler, Tesseract, SQLite and Notmuch
	// over authenticated MCP, not just the host-installed tools.
	seedRaw(t, "documents@example.com", "From: documents@example.com\r\nTo: tester\r\nSubject: native document\r\n"+
		"Message-ID: <document-live@example.com>\r\nDate: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=DOC\r\n\r\n"+
		"--DOC\r\nContent-Type: text/plain\r\n\r\nSee attached.\r\n"+
		"--DOC\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=official.pdf\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString(documentFixturePDF())+"\r\n--DOC--\r\n")
	call("refresh", map[string]any{"account":"testbox"})
	documentDeadline:=time.Now().Add(time.Minute)
	for !strings.Contains(call("ids",map[string]any{"query":"id:document-live@example.com"}),"document-live@example.com"){
		if time.Now().After(documentDeadline){t.Fatal("document fixture never arrived")}
		time.Sleep(time.Second)
	}
	for _, mode:=range []string{"never","always"}{
		got:=call("attachment_text",map[string]any{"id":"document-live@example.com","part":3,"ocr":mode,"page_count":1})
		if !strings.Contains(got,"1234567"){t.Fatalf("attachment_text %s: %s",mode,got)}
	}
	got:=call("search_attachments",map[string]any{"text":"1234567","query":"from:documents@example.com"})
	if !strings.Contains(got,"document-live@example.com"){t.Fatalf("attachment search: %s",got)}
	got=call("attachment_index_status",map[string]any{})
	if !strings.Contains(got,"unique_ranges"){t.Fatalf("attachment index status: %s",got)}

	if st := call("status", map[string]any{}); !strings.Contains(st, "full mirror") {
		t.Fatalf("status does not report the mirror state:\n%s", st)
	}

	// README quick start: a local client attaches to the running daemon through
	// docker exec, and the bridge answers tools/list over the socket.
	bridged := mcpOverStdin(t, exec.Command("docker", "compose", "-p", "ymm-live", "-f", "testdata/live/compose.live.yaml",
		"exec", "-T", "your-mail-mcp", "your-mail-mcp", "stdio"))
	if got := strings.Count(bridged, `"name":"`); got < 15 {
		t.Fatalf("want at least 15 tool names over the docker exec bridge, got %d:\n%s", got, bridged)
	}
}

// TestLiveBareImageAnswersToolsList is the property every directory checks:
// the shipped image, run with no environment and no volumes, speaks MCP on
// stdin and lists its tools.
func TestLiveBareImageAnswersToolsList(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if out, err := exec.Command("docker", "build", "-t", "ymm-live-bare", ".").CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v\n%s", err, out)
	}

	out := mcpOverStdin(t, exec.Command("docker", "run", "-i", "--rm", "ymm-live-bare"))
	if got := strings.Count(out, `"name":"`); got < 11 {
		t.Fatalf("want at least 11 tool names in tools/list, got %d:\n%s", got, out)
	}
}
