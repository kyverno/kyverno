// Tests for .github/workflows/comment-conformance.yaml.
// Run with: node .github/tests/comment-conformance.test.mjs
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { fakeCore, runScript } from './inline-script.mjs';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const workflowPath = '.github/workflows/comment-conformance.yaml';
const workflowText = fs.readFileSync(path.join(root, workflowPath), 'utf8');

/** Extracts all `script: |` blocks in order from the workflow file. */
function inlineScripts(text) {
  const lines = text.split('\n');
  const scripts = [];
  for (let i = 0; i < lines.length; i++) {
    if (!lines[i].trimEnd().endsWith('script: |')) continue;
    const indent = lines[i + 1].match(/^ */)[0].length;
    const out = [];
    for (let j = i + 1; j < lines.length; j++) {
      if (lines[j].trim() !== '' && lines[j].match(/^ */)[0].length < indent) break;
      out.push(lines[j].slice(indent));
    }
    scripts.push(out.join('\n'));
  }
  return scripts;
}

const [prepareScript, acknowledgeScript] = inlineScripts(workflowText);
assert.ok(prepareScript, 'expected prepare inline script in comment-conformance.yaml');
assert.ok(acknowledgeScript, 'expected acknowledge inline script in comment-conformance.yaml');

const VALID_SHA = 'a'.repeat(40);

function makeCore() {
  const base = fakeCore();
  const outputs = {};
  return {
    ...base,
    outputs,
    setOutput: (k, v) => { outputs[k] = v; },
  };
}

async function runPrepare({
  body = '/conformance',
  username = 'maintainer',
  permission = 'write',
  permissionError = null,
  pr = { state: 'open', head: { sha: VALID_SHA } },
  prNumber = 19065,
} = {}) {
  const core = makeCore();
  let pullsCalled = false;
  let permCalled = false;
  const github = {
    rest: {
      repos: {
        getCollaboratorPermissionLevel: async args => {
          permCalled = true;
          assert.equal(args.username, username);
          if (permissionError) throw permissionError;
          return { data: { permission } };
        },
      },
      pulls: {
        get: async args => {
          pullsCalled = true;
          assert.equal(args.pull_number, prNumber);
          return { data: pr };
        },
      },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    issue: { number: prNumber },
    payload: {
      comment: {
        id: 12345,
        body,
        user: username ? { login: username } : null,
      },
    },
  };
  await runScript(prepareScript, { github, core, context });
  return { outputs: core.outputs, log: core.log, pullsCalled, permCalled };
}

test('authorized write/maintain/admin user resolves open PR head SHA', async () => {
  for (const permission of ['write', 'maintain', 'admin']) {
    const res = await runPrepare({ permission });
    assert.equal(res.outputs.authorized, 'true');
    assert.equal(res.outputs.sha, VALID_SHA);
    assert.equal(res.permCalled, true);
    assert.equal(res.pullsCalled, true);
  }
});

test('accepts /conformance with trailing whitespace or additional lines', async () => {
  for (const body of ['/conformance   ', '/conformance\nplease test this', '/conformance please']) {
    const res = await runPrepare({ body });
    assert.equal(res.outputs.authorized, 'true');
    assert.equal(res.outputs.sha, VALID_SHA);
  }
});

test('rejects prefix collisions like /conformance-foo without calling GitHub API', async () => {
  const res = await runPrepare({ body: '/conformance-foo' });
  assert.equal(res.outputs.authorized, 'false');
  assert.equal(res.outputs.sha, undefined);
  assert.equal(res.permCalled, false);
  assert.equal(res.pullsCalled, false);
});

test('rejects users without write access and does not fetch PR', async () => {
  for (const permission of ['read', 'triage', 'none']) {
    const res = await runPrepare({ permission });
    assert.equal(res.outputs.authorized, 'false');
    assert.equal(res.outputs.sha, undefined);
    assert.equal(res.pullsCalled, false);
  }
});

test('treats 404 from collaborator permission lookup as unauthorized', async () => {
  const err = Object.assign(new Error('Not Found'), { status: 404 });
  const res = await runPrepare({ permissionError: err });
  assert.equal(res.outputs.authorized, 'false');
  assert.equal(res.outputs.sha, undefined);
  assert.equal(res.pullsCalled, false);
});

test('rethrows non-404 errors from collaborator permission lookup', async () => {
  const err = Object.assign(new Error('Service Unavailable'), { status: 503 });
  await assert.rejects(() => runPrepare({ permissionError: err }), /Service Unavailable/);
});

test('ignores /conformance on closed pull requests', async () => {
  const res = await runPrepare({ pr: { state: 'closed', head: { sha: VALID_SHA } } });
  assert.equal(res.outputs.authorized, 'false');
  assert.equal(res.outputs.sha, undefined);
});

test('fails when open PR returns an invalid head SHA', async () => {
  await assert.rejects(
    () => runPrepare({ pr: { state: 'open', head: { sha: 'not-a-sha' } } }),
    /Unable to resolve a valid head SHA/,
  );
});

test('acknowledge script creates +1 reaction on the comment', async () => {
  const calls = [];
  const core = makeCore();
  const github = {
    rest: {
      reactions: {
        createForIssueComment: async args => { calls.push(args); },
      },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: { comment: { id: 7421410360 } },
  };
  await runScript(acknowledgeScript, { github, core, context });
  assert.deepEqual(calls, [{
    owner: 'kyverno',
    repo: 'kyverno',
    comment_id: 7421410360,
    content: '+1',
  }]);
});

test('acknowledge script warns instead of failing if comment was deleted (404)', async () => {
  const core = makeCore();
  const github = {
    rest: {
      reactions: {
        createForIssueComment: async () => {
          throw Object.assign(new Error('Not Found'), { status: 404 });
        },
      },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: { comment: { id: 7421410360 } },
  };
  await runScript(acknowledgeScript, { github, core, context });
  assert.ok(core.log.some(l => l.startsWith('warning:')));
});

test('workflow enforces least-privilege permissions and checks out the resolved PR SHA everywhere', () => {
  const lines = workflowText.split('\n');
  const jobBlock = name => {
    const start = lines.findIndex(l => l === `  ${name}:`);
    assert.ok(start >= 0, `missing job ${name}`);
    const out = [];
    for (let i = start + 1; i < lines.length; i++) {
      if (/^  [a-z-]+:$/.test(lines[i])) break;
      out.push(lines[i]);
    }
    return out.join('\n');
  };

  assert.match(workflowText, /^permissions: \{\}$/m);

  // prepare has only read permissions and never checks out code
  const prepare = jobBlock('prepare');
  assert.doesNotMatch(prepare, /actions\/checkout/);
  assert.doesNotMatch(prepare, /: write/);

  // acknowledge has issues: write + pull-requests: write, needs prepare, and never checks out code
  const acknowledge = jobBlock('acknowledge');
  assert.doesNotMatch(acknowledge, /actions\/checkout/);
  assert.match(acknowledge, /issues: write/);
  assert.match(acknowledge, /pull-requests: write/);
  assert.match(acknowledge, /needs\.prepare\.outputs\.authorized == 'true'/);

  // images and cli stay read-only, depend on prepare, gate on authorization + sha, and check out the resolved PR head SHA without persisting credentials
  for (const name of ['images', 'cli']) {
    const job = jobBlock(name);
    assert.doesNotMatch(job, /: write/);
    assert.match(job, /needs:\n\s+- prepare\b/);
    assert.match(job, /needs\.prepare\.outputs\.authorized == 'true'/);
    assert.match(job, /needs\.prepare\.outputs\.sha != ''/);
    assert.match(job, /contents: read/);
    assert.match(job, /ref: \$\{\{ needs\.prepare\.outputs\.sha \}\}/);
    assert.match(job, /persist-credentials: false/);
    assert.doesNotMatch(job, /github\.ref_name/);
  }

  // conformance-tests stays read-only, depends on prepare, gates on authorization + sha, and passes the resolved PR head SHA via input ref
  const conformance = jobBlock('conformance-tests');
  assert.doesNotMatch(conformance, /: write/);
  assert.match(conformance, /needs:\n\s+- prepare\b/);
  assert.match(conformance, /needs\.prepare\.outputs\.authorized == 'true'/);
  assert.match(conformance, /needs\.prepare\.outputs\.sha != ''/);
  assert.match(conformance, /contents: read/);
  assert.match(conformance, /packages: read/);
  assert.match(conformance, /uses: \.\/\.github\/workflows\/tests-conformance\.yaml/);
  assert.match(conformance, /ref: \$\{\{ needs\.prepare\.outputs\.sha \}\}/);
});
