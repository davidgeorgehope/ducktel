package writer

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

// A quiet writer still flushes, it just does not log each successful flush.
func TestQuietFlushDoesNotLog(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	for _, quiet := range []bool{false, true} {
		buf.Reset()
		dir := t.TempDir()
		w := New(dir, time.Hour, 1000)
		w.SetQuiet(quiet)
		w.Add([]TraceSpan{span("api")})
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if n := len(parquetFiles(t, dir)); n != 1 {
			t.Fatalf("quiet=%v: %d parquet file(s), want 1", quiet, n)
		}
		if logged := strings.Contains(buf.String(), "flush: traces wrote"); logged == quiet {
			t.Errorf("quiet=%v: flush line logged=%v: %q", quiet, logged, buf.String())
		}
	}
}
