import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {spawnSync} from 'node:child_process';
import {report, reportConfig} from './report.mjs';

const env = {
  BERTH_REPORT_URL: 'https://panel.example', BERTH_REPORT_AUDIENCE: 'berth:panel.example',
  BERTH_REPORT_BUILD_ID: 'rb_example', BERTH_REPORT_IMAGE: 'ghcr.io/owner/repo/service',
  BERTH_REPORT_DIGEST: 'sha256:'+'a'.repeat(64), BERTH_REPORT_SHA: 'b'.repeat(40),
  GITHUB_RUN_ID: '123', GITHUB_RUN_ATTEMPT: '2',
  ACTIONS_ID_TOKEN_REQUEST_URL: 'https://oidc.example/token?x=1', ACTIONS_ID_TOKEN_REQUEST_TOKEN: 'request-secret',
};

test('OIDC audience and callback bind exact artifact and run', async () => {
  const calls=[];
  await report(env, async (url, options) => {
    calls.push({url:String(url),options});
    return calls.length===1 ? new Response(JSON.stringify({value:'oidc-jwt'})) : new Response('{}');
  });
  assert.equal(new URL(calls[0].url).searchParams.get('audience'),env.BERTH_REPORT_AUDIENCE);
  assert.equal(calls[0].options.headers.Authorization,'Bearer request-secret');
  assert.equal(calls[1].url,'https://panel.example/api/v1/builds/callback');
  assert.equal(calls[1].options.headers.Authorization,'Bearer oidc-jwt');
  assert.deepEqual(JSON.parse(calls[1].options.body),{build_id:'rb_example',run_id:123,run_attempt:2,status:'succeeded',image:env.BERTH_REPORT_IMAGE,digest:env.BERTH_REPORT_DIGEST,built_sha:env.BERTH_REPORT_SHA});
  assert.ok(calls.every(c=>c.options.redirect==='error' && c.options.signal));
});

test('invalid inputs never request OIDC', async () => {
  for (const patch of [
    {BERTH_REPORT_URL:'http://panel.example'}, {BERTH_REPORT_URL:'https://user:pass@panel.example'},
    {BERTH_REPORT_URL:'https://panel.example?target=evil'}, {BERTH_REPORT_DIGEST:'latest'},
    {BERTH_REPORT_SHA:'main'}, {BERTH_REPORT_IMAGE:'ghcr.io/owner/repo:tag'},
    {GITHUB_RUN_ID:'9007199254740992'}, {GITHUB_RUN_ATTEMPT:'0'}, {BERTH_REPORT_BUILD_ID:'bad\noutput=x'},
    {ACTIONS_ID_TOKEN_REQUEST_URL:'http://oidc.example'},
  ]) {
    await assert.rejects(report({...env,...patch},()=>{assert.fail('unexpected network call');}));
  }
});

test('external report permits absent build id',()=> {
  assert.equal(reportConfig({...env,BERTH_REPORT_BUILD_ID:''}).body.build_id,'');
});

test('HTTP and bounded OIDC failures fail closed',async()=> {
  await assert.rejects(report(env,async()=>new Response('{}',{status:403})));
  await assert.rejects(report(env,async()=>new Response('x'.repeat(65537))));
  await assert.rejects(report(env,async()=>new Response('{}')));
  let calls=0;
  await assert.rejects(report(env,async()=>++calls===1?new Response('{"value":"jwt"}'):new Response('{}',{status:409})));
});

test('workflow contracts and inline Python compile without source execution',()=> {
  const root=new URL('../../',import.meta.url);
  const workflow=readFileSync(new URL('.github/workflows/build.yml',root),'utf8');
  const caller=readFileSync(new URL('examples/berth-build.yml',root),'utf8');
  // Ruby/Psych is used only to parse trusted YAML; YAML 1.1 represents on as true.
  const parsed=spawnSync('ruby',['-ryaml','-rjson','-e','puts JSON.generate(YAML.load(STDIN.read))'],{input:workflow,encoding:'utf8'});
  assert.equal(parsed.status,0,parsed.stderr);
  const w=JSON.parse(parsed.stdout);
  assert.deepEqual(Object.keys(w.true.workflow_call.inputs).sort(),['berth_build_id','config']);
  assert.deepEqual(w.jobs.build.permissions,{contents:'read'});
  assert.deepEqual(w.jobs.publish.permissions,{contents:'none',packages:'write','id-token':'write'});
  assert.equal(w.jobs.publish['runs-on'],'ubuntu-latest');
  assert.equal(w.jobs.publish.needs,'build');
  assert.ok(w.jobs.build.steps.some(s=>s.with?.['persist-credentials']===false));
  assert.ok(!w.jobs.publish.steps.some(s=>s.uses?.startsWith('actions/checkout')));
  for (const job of Object.values(w.jobs)) for (const step of job.steps) {
    if (step.uses) assert.match(step.uses,/@[a-f0-9]{40}$/);
    if (step.run) {
      assert.ok(!step.run.includes('${{'),'workflow expressions cannot be interpolated into shell');
      const match=step.run.match(/^python3 -I - <<'PY'\n([\s\S]*)\nPY\n?$/);
      if (match) {
        const compile=spawnSync('python3',['-I','-c','import ast,sys; ast.parse(sys.stdin.read())'],{input:match[1],encoding:'utf8'});
        assert.equal(compile.status,0,compile.stderr);
      }
    }
  }
  assert.match(caller,/berth_build_id:/);
  assert.match(caller,/config:/);
  assert.match(workflow,/not c\['preview'\] or c\['cache'\] == 'none'/);
  assert.equal(w.jobs.build['timeout-minutes'], '${{ fromJSON(inputs.config).timeout_minutes }}');
  assert.match(workflow,/secret = secret_dir \/ 'npm-token'/);
  assert.ok(!workflow.includes("secret = tmp / 'npm-token'"));
  assert.match(workflow,/remote OCI descriptor URLs are forbidden/);
  assert.match(workflow,/--provenance=false/);
  assert.match(workflow,/org.opencontainers.image.revision/);
});
