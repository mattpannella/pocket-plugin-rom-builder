package protocol

import "testing"

func TestKillIsAcceptedInEveryForm(t *testing.T) {
	for _, in := range []string{`"Kill"`, `{"Kill":null}`, `{"Kill":{}}`} {
		m, err := ParseHostMessage([]byte(in))
		if err != nil || !m.Kill {
			t.Errorf("%s: got %+v, %v", in, m, err)
		}
	}
}

func TestAnswerIsParsed(t *testing.T) {
	m, err := ParseHostMessage([]byte(`{"Answer":{"name":"continue","value":"Stop"}}`))
	if err != nil || m.Kill || m.Name != "continue" || m.Value != "Stop" {
		t.Fatalf("got %+v, %v", m, err)
	}
	for _, bad := range []string{`"Bogus"`, `{"Answer":{"name":1}}`, `[]`, `nope`} {
		if _, err := ParseHostMessage([]byte(bad)); err == nil {
			t.Errorf("%s: expected an error", bad)
		}
	}
}

func TestPluginMessages(t *testing.T) {
	if got := string(Exit()); got != `"Exit"` {
		t.Errorf("Exit: %s", got)
	}
	want := `{"Choice":{"choices":["a","b"],"name":"n","query":"q"}}`
	if got := string(Choice("n", "q", []string{"a", "b"})); got != want {
		t.Errorf("Choice: %s", got)
	}
	if got := string(Text("n", "q")); got != `{"Text":{"name":"n","query":"q"}}` {
		t.Errorf("Text: %s", got)
	}
}
