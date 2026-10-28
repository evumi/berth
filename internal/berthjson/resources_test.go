package berthjson

import "testing"

func TestResourceDeclarations(t *testing.T) {
	c, e := ParseBerth([]byte(`{"worker":{"framework":"tanstack-start"},"capabilities":["kv","alarms","cron"],"queues":[{"name":"mail","mode":"push","path":"/__berth/events","max_batch_timeout":0}],"buckets":[{"name":"uploads"}]}`))
	if e != nil {
		t.Fatal(e)
	}
	if c.Worker == nil || !c.HasResources() || c.Queues[0].ConsumerServiceID != "self" || c.Queues[0].MaxBatchTimeout != 0 || c.Buckets[0].Permission != "write" {
		t.Fatalf("%+v", c)
	}
	for _, s := range []string{
		`{"capabilities":["unknown"]}`, `{"capabilities":["kv","kv"]}`, `{"capabilities":null}`,
		`{"queues":[{"name":"mail","batch_size":4}]}`, `{"queues":[{"name":"mail","max_batch_size":0}]}`, `{"queues":[{"name":"mail","max_batch_size":null}]}`,
		`{"queues":[{"name":"mail","mode":"push","path":"https://evil"}]}`, `{"queues":[{"name":"mail","mode":"pull","path":"/"}]}`,
		`{"queues":[{"name":"mail","consumer_service_id":"another","path":"/"}]}`, `{"queues":[{"name":"mail"},{"name":"mail"}]}`,
		`{"buckets":[{"name":"uploads","permission":null}]}`, `{"buckets":[{"name":"uploads","public":true}]}`, `{"buckets":[{"name":"uploads","permission":"admin"}]}`, `{"buckets":[{"name":"bad..name"}]}`, `{"buckets":[{"name":"one"},{"name":"two"}]}`,
	} {
		t.Run(s, func(t *testing.T) {
			if _, e := ParseBerth([]byte(s)); e == nil {
				t.Fatal("accepted invalid declarations")
			}
		})
	}
}
