package sandbox

import (
	"testing"
	"time"
)

func TestDockerRestartIsolation(t *testing.T) {
	w := newWorkspace(t, python)
	w.AddFile("main.py", []byte(`from pathlib import Path
assert not Path("leftover").exists()
assert not Path("/tmp/leftover").exists()
Path("leftover").touch()
Path("/tmp/leftover").touch()
try:
    Path("/work/box/data").write_text("leak")
except OSError:
    pass
else:
    raise AssertionError("writable inputs")
print(input(),Path("data").read_text())
`), 0o644)
	spec := RunSpec{Restartable: true, Image: python, Cmd: []string{"python3", "main.py"}, TimeLimit: 5 * time.Second, MemoryBytes: 128 * mb}
	var id string
	for _, s := range []string{"123", "9", "567"} {
		w.AddFile("data", []byte(s), 0o644)
		spec.Stdin = []byte(s + "\n")
		res := run(t, w, spec)
		if res.ExitCode != 0 || string(res.Stdout) != s+" "+s+"\n" || w.tests == "" || (id != "" && id != w.tests) {
			t.Fatalf("restart output=%q err=%q exit=%d", res.Stdout, res.Stderr, res.ExitCode)
		}
		id = w.tests
	}
	spec.MemoryBytes *= 2
	if _, err := w.Run(t.Context(), spec); err == nil {
		t.Fatal("changed limits accepted")
	}
}

func TestDockerRestartAfterFailure(t *testing.T) {
	w := newWorkspace(t, alpine)
	spec := sh("read n; if [ \"$n\" = slow ]; then sleep 5; else echo \"$n\"; exit \"$n\"; fi")
	spec.Restartable = true
	spec.TimeLimit = time.Second
	for _, s := range []string{"1", "slow", "0"} {
		spec.Stdin = []byte(s + "\n")
		res := run(t, w, spec)
		if (s == "slow") != res.TimedOut || (s == "1" && res.ExitCode != 1) || (s == "0" && (res.ExitCode != 0 || string(res.Stdout) != "0\n")) {
			t.Fatalf("unexpected result on %s: %+v", s, res)
		}
	}
}
