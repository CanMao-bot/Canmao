package web

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pythonFixture(t *testing.T) *Service {
	t.Helper()
	s := New(Config{})
	if _, _, err := s.pythonCommand(); err != nil {
		t.Skip("Python interpreter required for worker protocol test")
	}
	return s
}

func workerFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.py")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkerErrorAndCancellation(t *testing.T) {
	s := pythonFixture(t)
	script := workerFixture(t, "import json,sys\nprint(json.dumps({'ok':False,'error':'worker dependency missing'}))\nsys.exit(1)\n")
	if _, err := s.runScript(context.Background(), script, nil); err == nil || !strings.Contains(err.Error(), "worker dependency missing") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.runScript(ctx, script, nil); err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatal(err)
	}
}

func TestCaptureScopedStorageAndInvalidPaths(t *testing.T) {
	s := pythonFixture(t)
	script := workerFixture(t, "import json,sys\no=json.load(sys.stdin)\nopen(o['output'],'wb').write(b'\\x89PNG\\r\\n\\x1a\\nfixture')\nprint(json.dumps({'ok':True,'text':'captured'}))\n")
	called := 0
	s.SetImageHandler(func(ctx context.Context, name string, data []byte, send bool) (string, error) {
		called++
		if name != "截图.png" || !strings.HasPrefix(string(data), "\x89PNG") || send {
			t.Fatal(name, send)
		}
		return "saved", nil
	})
	tool := s.NewBrowserTool(script)
	args := map[string]interface{}{"action": "screenshot", "url": "https://example.com", "extra": "截图", "send": false}
	result, err := tool.Callback(context.Background(), args)
	if err != nil || result != "saved" || called != 1 {
		t.Fatal(result, err)
	}
	for _, name := range []string{"../outside.png", `C:\outside.png`, "/tmp/out.png"} {
		args["extra"] = name
		if _, err := tool.Callback(context.Background(), args); err == nil {
			t.Fatal("accepted path", name)
		}
	}
	for _, address := range []string{"file:///etc/passwd", "javascript:alert(1)", "data:text/html,hello"} {
		if _, err := tool.Callback(context.Background(), map[string]interface{}{"action": "open", "url": address}); err == nil {
			t.Fatal("accepted URL", address)
		}
	}
	if called != 1 {
		t.Fatal("invalid requests saved captures")
	}
	bad := workerFixture(t, "import json,sys\no=json.load(sys.stdin)\nopen(o['output'],'wb').write(b'not a png')\nprint(json.dumps({'ok':True}))\n")
	if _, err := s.NewDesktopScreenshotTool(bad).Callback(context.Background(), nil); err == nil {
		t.Fatal("invalid capture treated as success")
	}
}
