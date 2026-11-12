package cli

var transferCases = []specCase{
	{spec: "org export", args: []string{"export", "--org", "org_1"}, method: "POST", uri: org + "/export", body: `{}`},
	{spec: "org export", args: []string{"export", "--org", "org_1", "--projects", "prj_1, prj_2", "--format", "yaml"}, method: "POST", uri: org + "/export", body: `{"project_ids":["prj_1","prj_2"],"format":"yaml"}`},
	{spec: "org export", args: []string{"export", "--org", "org_1", "--services", "svc_1", "--include-values", "--passphrase-file", "@FILE@"}, file: "a long passphrase\n",
		method: "POST", uri: org + "/export", body: `{"service_ids":["svc_1"],"include_values":true,"passphrase":"a long passphrase"}`},
	{spec: "org import", args: []string{"import", "--org", "org_1", "--file", "@FILE@", "--dry-run"}, file: "apiVersion: berth.dev/v1\nkind: BerthExport\n",
		method: "POST", uri: org + "/import?dry_run=1", body: `{"document_text":"apiVersion: berth.dev/v1\nkind: BerthExport\n"}`},
	{spec: "org import", args: []string{"import", "--org", "org_1", "--file", "@FILE@", "--conflict", "overwrite", "--into-project", "prj_1"}, file: `{"apiVersion":"berth.dev/v1"}`,
		method: "POST", uri: org + "/import", body: `{"document_text":"{\"apiVersion\":\"berth.dev/v1\"}","conflict":"overwrite","project_id":"prj_1"}`},

	{args: []string{"export", "--org", "org_1", "--include-values"}, errContains: "required together"},
	{args: []string{"import", "--org", "org_1", "--dry-run"}, errContains: "--file is required"},
	{args: []string{"import", "--org", "org_1", "--file", "-", "--passphrase-file", "-"}, errContains: "cannot both read stdin"},
	{args: []string{"import", "--org", "org_1", "--file", "@FILE@", "--conflict", "merge"}, file: "x", errContains: "--conflict must be"},
}
