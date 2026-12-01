package operator

import (
	"testing"

	"k8s.io/client-go/rest"
)

func TestNewClusterRaisesClientThrottle(t *testing.T) {
	c, err := NewCluster(&rest.Config{Host: "https://example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Config.QPS != clusterQPS || c.Config.Burst != clusterBurst {
		t.Fatalf("got QPS %v burst %d, want %d/%d", c.Config.QPS, c.Config.Burst, clusterQPS, clusterBurst)
	}
	c, err = NewCluster(&rest.Config{Host: "https://example.invalid", QPS: 7, Burst: 9})
	if err != nil {
		t.Fatal(err)
	}
	if c.Config.QPS != 7 || c.Config.Burst != 9 {
		t.Fatalf("explicit limits overridden: %v/%d", c.Config.QPS, c.Config.Burst)
	}
}
