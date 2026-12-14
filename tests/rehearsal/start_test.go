//go:build rehearsal

package rehearsal

import (
	"strings"
	"testing"
)

func TestAWorldAnswers(t *testing.T) {
	w := newWorld(t, setup{})
	if status, body := w.request("owner", "GET", "/00000000-0000-4000-8000-000000000000", ""); status != 404 || body != `{"error":"operation_not_found"}` {
		t.Errorf("an unknown release: %d %s", status, body)
	}
	for stage := range stages {
		if w.runs(stage) != "a" {
			t.Errorf("%s runs %q", stage, w.runs(stage))
		}
	}
	out, problems, code := command("", "exec", w.id+"-client", "python", "-c", "import socket; socket.create_connection(('example.com', 443), 5)")
	if code == 0 {
		t.Errorf("the world reaches the internet: %s%s", out, problems)
	}
	for _, name := range []string{"beacon", "worker"} {
		out, problems, _ := command("", "logs", w.id+"-"+name)
		if strings.Contains(strings.ToLower(out+problems), "error") {
			t.Errorf("%s: %s%s", name, out, problems)
		}
	}
	// The Worker looks at the first host through its document.
	id := w.submit("b", "first")
	w.until(id, "past its first look", func(r release) bool { return r.Stages[0].ReplacesImage == digest("a") })
}
