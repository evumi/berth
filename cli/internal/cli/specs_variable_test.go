package cli

const penv = org + "/projects/prj_1/environments/env_1"

var variableCases = []specCase{
	{spec: "variable list", args: []string{"variable", "list", "--org", "org_1", "--env", "env_1"}, method: "GET", uri: org + "/environments/env_1/variables"},
	{spec: "variable set", args: []string{"variable", "set", "--org", "org_1", "--env", "env_1", "--key", "API_KEY", "--value", "v1"}, method: "PUT", uri: org + "/environments/env_1/variables", body: `{"items":[{"key":"API_KEY","value":"v1"}]}`},
	{spec: "variable set", args: []string{"variable", "set", "--org", "org_1", "--env", "env_1", "--key", "TOKEN", "--value-file", "@FILE@", "--service", "svc_1", "--build-time"}, file: "from-file\n", method: "PUT", uri: org + "/environments/env_1/variables", body: `{"items":[{"key":"TOKEN","value":"from-file","service_id":"svc_1","build_time":true}]}`},
	{spec: "variable set", args: []string{"variable", "set", "--org", "org_1", "--env", "env_1", "--data-file", "@FILE@"}, file: `{"items":[{"key":"A","value":"1"},{"key":"B","value":"2"}]}`, method: "PUT", uri: org + "/environments/env_1/variables", body: `{"items":[{"key":"A","value":"1"},{"key":"B","value":"2"}]}`},
	{spec: "variable delete", args: []string{"variable", "delete", "--org", "org_1", "--variable", "var_1"}, method: "DELETE", uri: org + "/variables/var_1"},
	{spec: "variable copy", args: []string{"variable", "copy", "--org", "org_1", "--env", "env_1", "--from", "env_2", "--keys", "A, B"}, method: "POST", uri: org + "/environments/env_1/variables/copy", body: `{"from_environment":"env_2","keys":["A","B"]}`},
	{spec: "variable copy", args: []string{"variable", "copy", "--org", "org_1", "--env", "env_1", "--from", "env_1", "--from-service", "svc_old", "--to-service", "svc_new", "--keys", "KEY"}, method: "POST", uri: org + "/environments/env_1/variables/copy", body: `{"from_environment":"env_1","from_service_id":"svc_old","to_service_id":"svc_new","keys":["KEY"]}`},
	{args: []string{"variable", "copy", "--org", "org_1", "--env", "env_1", "--from", "env_1", "--from-service", "svc_old", "--keys", "KEY"}, errContains: "required together"},
	{spec: "variable reveal", args: []string{"variable", "reveal", "--org", "org_1", "--env", "env_1", "--variable", "var_1"}, method: "POST", uri: org + "/environments/env_1/variables/var_1/reveal"},

	{spec: "service-file list", args: []string{"service-file", "list", "--org", "org_1", "--env", "env_1", "--service", "svc_1"}, method: "GET", uri: org + "/environments/env_1/services/svc_1/files"},
	{spec: "service-file set", args: []string{"service-file", "set", "--org", "org_1", "--env", "env_1", "--service", "svc_1", "--path", "/etc/app.yml", "--content-file", "@FILE@", "--mode", "0640", "--uid", "65534"}, file: "a: 1\n", method: "PUT", uri: org + "/environments/env_1/services/svc_1/files", body: `{"content":"a: 1\n","mode":416,"path":"/etc/app.yml","uid":65534}`},
	{spec: "service-file set", args: []string{"service-file", "set", "--org", "org_1", "--env", "env_1", "--service", "svc_1", "--path", "/etc/raw.txt", "--content-file", "@FILE@"}, file: "no-trailing-newline", method: "PUT", uri: org + "/environments/env_1/services/svc_1/files", body: `{"content":"no-trailing-newline","path":"/etc/raw.txt"}`},
	{args: []string{"service-file", "set", "--org", "org_1", "--env", "env_1", "--service", "svc_1", "--path", "/etc/app.yml"}, errContains: "--content or --content-file is required"},
	{spec: "service-file delete", args: []string{"service-file", "delete", "--org", "org_1", "--env", "env_1", "--service", "svc_1", "--file", "sfl_1"}, method: "DELETE", uri: org + "/environments/env_1/services/svc_1/files/sfl_1"},
	{spec: "variable inherited", args: []string{"variable", "inherited", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: org + "/services/svc_1/inherited-variables?environment=env_1"},
	{spec: "org-variable list", args: []string{"org-variable", "list", "--org", "org_1"}, method: "GET", uri: org + "/org-variables"},
	{spec: "org-variable set", args: []string{"org-variable", "set", "--org", "org_1", "--key", "API_KEY", "--value", "v1"}, method: "POST", uri: org + "/org-variables", body: `{"key":"API_KEY","value":"v1"}`},
	{spec: "org-variable set", args: []string{"org-variable", "set", "--org", "org_1", "--key", "TOKEN", "--value-file", "@FILE@", "--previews", "--build-time", "--projects", "prj_1, prj_2", "--services", "svc_1"}, file: "from-file\n", method: "POST", uri: org + "/org-variables", body: `{"build_time":true,"key":"TOKEN","previews":true,"project_ids":["prj_1","prj_2"],"service_ids":["svc_1"],"value":"from-file"}`},
	{spec: "org-variable update", args: []string{"org-variable", "update", "--org", "org_1", "--variable", "ovr_1", "--production=false", "--previews", "--projects", ""}, method: "PATCH", uri: org + "/org-variables/ovr_1", body: `{"previews":true,"production":false,"project_ids":[]}`},
	{spec: "org-variable update", args: []string{"org-variable", "update", "--org", "org_1", "--variable", "ovr_1", "--value", "rotated"}, method: "PATCH", uri: org + "/org-variables/ovr_1", body: `{"value":"rotated"}`},
	{spec: "org-variable delete", args: []string{"org-variable", "delete", "--org", "org_1", "--variable", "ovr_1"}, method: "DELETE", uri: org + "/org-variables/ovr_1"},
	{spec: "org-variable affected", args: []string{"org-variable", "affected", "--org", "org_1", "--variable", "ovr_1"}, method: "GET", uri: org + "/org-variables/ovr_1/affected"},
	{spec: "org-variable reveal", args: []string{"org-variable", "reveal", "--org", "org_1", "--variable", "ovr_1"}, method: "POST", uri: org + "/org-variables/ovr_1/reveal"},
	{args: []string{"org-variable", "set", "--org", "org_1", "--key", "K"}, errContains: "--value or --value-file is required"},
	{args: []string{"org-variable", "set", "--org", "org_1", "--key", "K", "--value", "a", "--value-file", "b"}, errContains: "exclusive"},

	{spec: "config get", args: []string{"config", "get", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "GET", uri: penv + "/config"},
	{spec: "config set", args: []string{"config", "set", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--document", `{"a":1}`, "--base-version", "3"}, method: "PUT", uri: penv + "/config", body: `{"document":{"a":1},"base_version":3}`},
	{spec: "config set", args: []string{"config", "set", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--data-file", "@FILE@"}, file: `{"document":{"b":true},"base_version":0}`, method: "PUT", uri: penv + "/config", body: `{"document":{"b":true},"base_version":0}`},
	{spec: "config versions", args: []string{"config", "versions", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--limit", "5"}, method: "GET", uri: penv + "/config/versions?limit=5"},
	{spec: "config version", args: []string{"config", "version", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--version", "7"}, method: "GET", uri: penv + "/config/versions/7"},
	{spec: "config rollback", args: []string{"config", "rollback", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--to", "2", "--base-version", "5"}, method: "POST", uri: penv + "/config/rollback", body: `{"version":2,"base_version":5}`},
	{spec: "config tokens", args: []string{"config", "tokens", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: org + "/projects/prj_1/config/tokens"},
	{spec: "config rotate-token", args: []string{"config", "rotate-token", "--org", "org_1", "--project", "prj_1"}, method: "POST", uri: org + "/projects/prj_1/config/rotate-token", body: `{}`},
	{spec: "config rotate-token", args: []string{"config", "rotate-token", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "POST", uri: org + "/projects/prj_1/config/rotate-token", body: `{"environment_id":"env_1"}`},

	// validation
	{args: []string{"variable", "set", "--org", "org_1", "--env", "env_1", "--value", "x"}, errContains: "--key with --value"},
	{args: []string{"variable", "set", "--org", "org_1", "--env", "env_1", "--key", "K"}, errContains: "--value or --value-file"},
	{args: []string{"variable", "set", "--org", "org_1", "--env", "env_1", "--key", "K", "--value", "a", "--value-file", "b"}, errContains: "exclusive"},
	{args: []string{"variable", "copy", "--org", "org_1", "--env", "env_1", "--from", "env_2"}, errContains: "--keys is required"},
	{args: []string{"config", "rollback", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--to", "2"}, errContains: "--to and --base-version"},
}
