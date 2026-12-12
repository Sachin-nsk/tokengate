package message

import "testing"

func TestDelete(t *testing.T) {
	r, err := Parse([]byte(`{"model":"m","output_config":{"effort":"high"},"max_tokens":5}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Delete("absent")
	if r.Modified() {
		t.Fatal("deleting a field that is not there must leave the body byte-for-byte unchanged")
	}
	r.Delete("output_config")
	if !r.Modified() || r.Raw("output_config") != nil {
		t.Fatal("field not removed")
	}
	b, _ := r.Body()
	if string(b) != `{"max_tokens":5,"model":"m"}` {
		t.Fatalf("body %s", b)
	}
	if c := r.Clone(); c.Raw("output_config") != nil {
		t.Fatal("clone sees the deleted field")
	}
}
