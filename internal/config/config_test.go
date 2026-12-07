package config

import "testing"

// The Helm chart lists EVERY replica (including the node itself) in
// CLUSTER_PEERS. The original code treated that list as "the other nodes" and
// added one for itself, so a 3-replica cluster computed a size of 4.
func TestOtherPeersExcludesSelf(t *testing.T) {
	peers := parsePeers("hippo-0:hippo-0.hl:7000:6379,hippo-1:hippo-1.hl:7000:6379,hippo-2:hippo-2.hl:7000:6379")
	if len(peers) != 3 {
		t.Fatalf("parsed %d peers", len(peers))
	}
	c := &Config{NodeID: "hippo-1", Cluster: ClusterConfig{Peers: peers}}
	others := c.OtherPeers()
	if len(others) != 2 {
		t.Fatalf("want 2 other peers, got %d", len(others))
	}
	for _, p := range others {
		if p.NodeID == "hippo-1" {
			t.Fatal("self must be filtered out")
		}
	}
	if others[0].Host != "hippo-0.hl" || others[0].RpcPort != "7000" || others[0].DataPort != "6379" {
		t.Fatalf("fields mis-parsed: %+v", others[0])
	}
}

func valid() *Config {
	return &Config{
		NodeID: "n", Mode: SingleMode,
		RAFT:    RaftConfig{MinElectionTimeout: 150, MaxElectionTimeout: 300, HeartbeatInterval: 50},
		Storage: StorageConfig{AofFsyncPolicy: "everysec"},
		Engine:  EngineConfig{ReadScope: "field"},
	}
}

func TestValidate(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*Config){
		"fsync policy":          func(c *Config) { c.Storage.AofFsyncPolicy = "sometimes" },
		"read scope":            func(c *Config) { c.Engine.ReadScope = "galaxy" },
		"heartbeat too slow":    func(c *Config) { c.RAFT.HeartbeatInterval = 100 },
		"max below min":         func(c *Config) { c.RAFT.MaxElectionTimeout = 100 },
		"cluster without peers": func(c *Config) { c.Mode = ClusterMode },
		"empty node id":         func(c *Config) { c.NodeID = "" },
	}
	for name, mutate := range bad {
		c := valid()
		mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}
