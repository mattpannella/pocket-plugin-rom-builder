package protocol

import "testing"

func TestKillIsAcceptedInEveryForm(t *testing.T) {
	for _, in := range []string{`"Kill"`, `{"Kill":null}`, `{"Kill":{}}`} {
		t.Run(in, func(t *testing.T) {
			m, err := ParseHostMessage([]byte(in))
			if err != nil || !m.Kill {
				t.Errorf("got %+v, %v", m, err)
			}
		})
	}
}

func TestAnswerIsParsed(t *testing.T) {
	m, err := ParseHostMessage([]byte(`{"Answer":{"name":"continue","value":"Stop"}}`))
	if err != nil || m.Kill || m.Name != "continue" || m.Value != "Stop" {
		t.Fatalf("got %+v, %v", m, err)
	}
	for _, bad := range []string{`"Bogus"`, `{"Answer":{"name":1}}`, `[]`, `nope`} {
		t.Run(bad, func(t *testing.T) {
			if _, err := ParseHostMessage([]byte(bad)); err == nil {
				t.Error("expected an error")
			}
		})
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
}
