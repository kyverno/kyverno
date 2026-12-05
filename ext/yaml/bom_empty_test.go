package yaml

import "testing"

func TestEmptyDocumentWithUTF8BOM(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"\uFEFF", "\uFEFF# comment\n", "\uFEFF  # comment\r\n\r\n"} {
		if !IsEmptyDocument([]byte(input)) {
			t.Errorf("BOM-only or comment-only input is not empty: %q", input)
		}
	}
	if IsEmptyDocument([]byte("\uFEFFapiVersion: v1\nkind: ConfigMap\n")) {
		t.Fatal("discarded a real resource")
	}
	docs, err := SplitDocuments([]byte("\uFEFF# comment\n---\napiVersion: v1\nkind: ConfigMap\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 {
		t.Fatalf("got %d resources, want 1", len(docs))
	}
}
