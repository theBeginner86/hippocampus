package benchutil

import (
	"math/rand"
	"testing"
)

func TestZipfSkewAndRange(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	n := 1000
	for _, theta := range []float64{0, 0.5, 0.99} {
		z := NewZipf(n, theta)
		counts := make([]int, n)
		const draws = 200000
		for i := 0; i < draws; i++ {
			v := z.Next(r)
			if v < 0 || v >= n {
				t.Fatalf("theta=%v out of range: %d", theta, v)
			}
			counts[v]++
		}
		top := float64(counts[0]) / draws
		t.Logf("theta=%.2f: item0 share=%.4f", theta, top)
		if theta == 0 && top > 0.003 {
			t.Fatalf("uniform should give item0 ~0.1%%, got %.4f", top)
		}
		if theta == 0.99 && top < 0.05 {
			t.Fatalf("theta 0.99 should concentrate load on item 0, got %.4f", top)
		}
		if theta > 0 && counts[0] < counts[n-1] {
			t.Fatal("rank 0 must be more popular than the last item")
		}
	}
}
