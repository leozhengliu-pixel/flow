package store

import (
	"context"
	"strings"
	"testing"
)

// A preview cut inside a link ends before the link, so no partial upload
// name reaches the file URL signing middleware (which cannot sign it) or the
// client; whole links and ordinary text are kept.
func TestResourceBodyPreviewEndsBeforeACutLink(t *testing.T) {
	lead := strings.Repeat("word ", 75) + "xx " // 378 runes
	tail := strings.Repeat(" tail", 100)
	for _, test := range []struct{ name, body, want string }{
		{"markdown image", lead + "![cut](/uploads/diagram.png)" + tail, lead},
		{"markdown link", lead + "[see](/uploads/diagram.png)" + tail, lead},
		{"absolute url", lead + "https://flow.test/uploads/diagram.png" + tail, lead},
		{"html image", lead + `<img alt="x" src="/uploads/diagram.png">` + tail, lead},
		{"autolink", lead + "<https://flow.test/uploads/diagram.png>" + tail, lead},
		{"cut scheme host", lead + "abcdefghijklm https://flow.test/uploads/x.png" + tail, lead + "abcdefghijklm "},
		{"cjk before the path", strings.Repeat("图", 380) + "/uploads/diagram.png" + tail, strings.Repeat("图", 380)},
		{"cjk after a slash", "和/" + strings.Repeat("或", 500), "和/" + strings.Repeat("或", 398)},
		{"text slash", strings.Repeat("a", 394) + " and/or more", strings.Repeat("a", 394) + " and"},
		{"whole link before the cut", "![early](/uploads/early.png) " + strings.Repeat("early body ", 100), "![early](/uploads/early.png) " + strings.Repeat("early body ", 100)[:371]},
		{"short body keeps its final link", "see /uploads/short.png", "see /uploads/short.png"},
	} {
		t.Run(test.name, func(t *testing.T) {
			chunked := func(ctx context.Context, _ string, visit func([]byte) error) error {
				for rest := test.body; rest != ""; {
					size := min(len(rest), 7)
					if err := visit([]byte(rest[:size])); err != nil {
						return err
					}
					rest = rest[size:]
				}
				return nil
			}
			for _, chunks := range []ResourceBodyChunks{nil, chunked} {
				got, err := resourceBodyPreview(t.Context(), test.body, chunks)
				if err != nil || got != test.want {
					t.Fatalf("preview of %q:\n got %q\nwant %q (%v)", test.name, got, test.want, err)
				}
			}
		})
	}
}
