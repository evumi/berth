package core

// StorageRaftPort is the container port a clustered storage member (docs/proposals/
// multi-node-object-storage.md) serves Raft on. It is published like the S3 port and forwarded
// east-west under the member's alias, so members on different nodes reach each other without host
// networking.
const StorageRaftPort = 9001

// StorageAPIPort is the S3 and inter-member API port of every storage member.
const StorageAPIPort = 9000

// StorageClusterArg is the sh $0 of a clustered member's start command. A cluster member is a
// managed storage service whose command carries it, which is how the deploy path knows to publish
// StorageRaftPort without a schema change.
const StorageClusterArg = "berth-s3-cluster-member"

// StorageClusterMember reports whether s is a member of a project's storage cluster.
func StorageClusterMember(s *Service) bool {
	return s != nil && s.Platform == PlatformStorage && len(s.Command) == 4 &&
		s.Command[0] == "sh" && s.Command[1] == "-c" && s.Command[3] == StorageClusterArg
}
