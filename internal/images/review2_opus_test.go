package images

import (
	"bytes"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A Set whose Out proves (errOut with the session's token, report.Prover) says every line of its
// own proven, a message with details and fixes (sayAll) as a one-line one (say): what the image
// rule says is the server's devopsy's.
//
// Review round 2, a bug: sayAll writes report.Lines to Out itself, past the Logger, so a
// Prover's Own never gets them and they go out as plain bytes: the image rule's refusals and
// warnings (a release's, a rollback's, an import's, a restore's) arrive unproven, while say's
// lines from the same Set are proven.
func TestSetSaysProvenThroughAProver(t *testing.T) {
	t.Parallel()
	const token = "f0123456789abcde0123456789abcde0"
	var out bytes.Buffer
	s := &Set{Out: report.Proving(&out, token)}
	s.say(report.WarnLevel, "one line")
	s.sayAll(report.ErrorLevel, "a refusal", []string{"db: a detail"}, report.Fix("accept it:", "devopsy @prod --release --accept-image db"))
	var proven []string
	var plain bytes.Buffer
	r := report.NewProofReader(sinkOf{&plain, &proven}).Token(token)
	_, _ = r.Write(out.Bytes())
	r.Flush()
	if plain.Len() > 0 {
		t.Errorf("lines of the Set's own went out unproven:\n%s", plain.String())
	}
	if got := strings.Join(proven, "\n"); !strings.Contains(got, "devopsy: warning: one line") || !strings.Contains(got, "devopsy: error: a refusal") || !strings.Contains(got, "$ devopsy @prod --release --accept-image db") {
		t.Errorf("proven: %q", got)
	}
}

// sinkOf is a report.Sink keeping plain bytes in plain and proven lines in proven.
type sinkOf struct {
	plain  *bytes.Buffer
	proven *[]string
}

func (s sinkOf) Write(p []byte) (int, error) { return s.plain.Write(p) }
func (s sinkOf) Proven(line string)          { *s.proven = append(*s.proven, line) }
func (s sinkOf) Relayed(line string)         { *s.proven = append(*s.proven, line) }
