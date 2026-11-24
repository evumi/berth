package agentpb

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// The object storage / CDN contract (docs/proposals/multi-node-object-storage.md WP0): every
// field added to an existing message sits in 220-239, away from the numbers other work takes
// next, and an agent that predates it skips the fields without failing.
func TestStorageContractFieldNumbers(t *testing.T) {
	for _, tt := range []struct {
		msg   protoreflect.Message
		field protoreflect.Name
		num   protoreflect.FieldNumber
	}{
		{(&Hello{}).ProtoReflect(), "edge_storage", 220},
		{(&Hello{}).ProtoReflect(), "s3_gateway", 221},
		{(&EnvConfig{}).ProtoReflect(), "storage", 220},
		{(&EdgeHost{}).ProtoReflect(), "storage", 220},
	} {
		f := tt.msg.Descriptor().Fields().ByName(tt.field)
		if f == nil || f.Number() != tt.num || f.Number() < 220 || f.Number() > 239 {
			t.Errorf("%s.%s: %v", tt.msg.Descriptor().Name(), tt.field, f)
		}
	}
	// New messages number from 1.
	for _, m := range []protoreflect.MessageDescriptor{(&EnvStorage{}).ProtoReflect().Descriptor(), (&EnvStorageMember{}).ProtoReflect().Descriptor(), (&EdgeStorage{}).ProtoReflect().Descriptor(), (&EdgeStorageCache{}).ProtoReflect().Descriptor()} {
		n := 0
		for i := range m.Fields().Len() {
			got := m.Fields().Get(i).Number()
			if got >= 400 && got <= 419 {
				continue // regional read standbys and keys without a redeploy
			}
			n++
			if int(got) != n {
				t.Errorf("%s field %s is number %d", m.Name(), m.Fields().Get(i).Name(), got)
			}
		}
	}
	for _, tt := range []struct {
		msg   protoreflect.Message
		field protoreflect.Name
		num   protoreflect.FieldNumber
	}{
		{(&EnvStorage{}).ProtoReflect(), "read_port", 400},
		{(&EnvStorage{}).ProtoReflect(), "bindings", 401},
		{(&EnvStorageMember{}).ProtoReflect(), "service_id", 400},
		{(&EnvStorageMember{}).ProtoReflect(), "read_only", 401},
	} {
		if f := tt.msg.Descriptor().Fields().ByName(tt.field); f == nil || f.Number() != tt.num {
			t.Errorf("%s.%s: %v", tt.msg.Descriptor().Name(), tt.field, f)
		}
	}
}

func TestStorageContractRoundTrip(t *testing.T) {
	in := &EdgeHost{Host: "cdn.example.org", Storage: &EdgeStorage{Bucket: "assets", Prefix: "a/", DiskShareMb: 64,
		Cache: &EdgeStorageCache{Mode: "ttl", TtlSeconds: 60, SwrSeconds: 300, MaxObjectMb: 8}}}
	b, err := proto.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out EdgeHost
	if err = proto.Unmarshal(b, &out); err != nil || !proto.Equal(in, &out) {
		t.Fatalf("round trip: %v %v", err, &out)
	}
	cfg := &EnvConfig{EnvId: "env", Storage: &EnvStorage{GatewayPort: 7400, Region: "nrt", Members: []*EnvStorageMember{{Addr: "100.64.0.1:9000", NodeId: "n1", Region: "nrt"}}}}
	if b, err = proto.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	var cfg2 EnvConfig
	if err = proto.Unmarshal(b, &cfg2); err != nil || !proto.Equal(cfg, &cfg2) {
		t.Fatalf("round trip: %v", err)
	}
	h, _ := proto.Marshal(&Hello{EdgeStorage: true, S3Gateway: true})
	var h2 Hello
	if err = proto.Unmarshal(h, &h2); err != nil || !h2.GetEdgeStorage() || !h2.GetS3Gateway() {
		t.Fatalf("hello: %v", err)
	}
}

// An older agent has no field 220 in EdgeHost, EnvConfig or Hello: decoding the new messages
// with their schemas minus the new fields must succeed and keep every old field.
func TestOlderAgentsSkipTheStorageFields(t *testing.T) {
	fd := protodesc.ToFileDescriptorProto(File_agent_v1_agent_proto)
	fd.Name = proto.String("agent/v1/agent_old.proto")
	for _, m := range fd.MessageType {
		switch m.GetName() {
		case "EdgeHost", "EnvConfig", "Hello":
			var keep []*descriptorpb.FieldDescriptorProto
			for _, f := range m.Field {
				if f.GetNumber() < 220 { // everything from 220 is this contract's
					keep = append(keep, f)
				}
			}
			m.Field = keep
		}
	}
	old, err := protodesc.NewFile(fd, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		msg  proto.Message
		want string // a field an older agent still reads
	}{
		{"EdgeHost", &EdgeHost{Host: "cdn.example.org", CacheOff: true, Storage: &EdgeStorage{Bucket: "assets"}}, "host"},
		{"EnvConfig", &EnvConfig{EnvId: "env_1", Storage: &EnvStorage{GatewayPort: 1}}, "env_id"},
		{"Hello", &Hello{NodeId: "n1", EdgeStorage: true, S3Gateway: true}, "node_id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, err := proto.Marshal(tt.msg)
			if err != nil {
				t.Fatal(err)
			}
			d := old.Messages().ByName(protoreflect.Name(tt.name))
			dyn := dynamicpb.NewMessage(d)
			if err := proto.Unmarshal(b, dyn); err != nil {
				t.Fatalf("an older agent failed to read it: %v", err)
			}
			if f := d.Fields().ByName(protoreflect.Name(tt.want)); f == nil || !dyn.Has(f) {
				t.Fatalf("lost %s", tt.want)
			}
			if len(dyn.GetUnknown()) == 0 {
				t.Fatal("the new fields should survive as unknown fields")
			}
		})
	}
}
