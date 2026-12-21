package portal

import "testing"

// The two callbacks set up the server before navigation and verify stored state afterwards.
func (testServer) writeWorkflowCases() map[string][2]func(*testing.T, testServer, map[string]string) {
	cases := adminWorkflowCases()
	for _, group := range []map[string][2]func(*testing.T, testServer, map[string]string){teamWorkflowCases(), refusalWorkflowCases()} {
		for id, pair := range group {
			if _, exists := cases[id]; exists {
				panic("duplicate write journey: " + id)
			}
			cases[id] = pair
		}
	}
	return cases
}

func TestWriteWorkflowCases(t *testing.T) {
	cases := testServer{}.writeWorkflowCases()
	if len(cases) != 27 {
		t.Errorf("got %d write and refusal journeys, want 27", len(cases))
	}
}
