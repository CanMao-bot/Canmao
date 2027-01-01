package ai

import "testing"

func TestSubagentMaxIterationsFloor500(t *testing.T) {
	cases := map[int]int{0: 500, 8: 500, 200: 500, 499: 500, 500: 500, 800: 800}
	for in, want := range cases {
		if got := subagentMaxIterations(in); got != want {
			t.Fatalf("subagentMaxIterations(%d) = %d, want %d", in, got, want)
		}
	}
}
