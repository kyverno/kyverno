// Tests for .github/workflows/issue-triage-label.yaml and .github/workflows/issue-queue-triage.md.
// Run with: node .github/tests/issue-triage-label.test.mjs
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const source = inlineScript('.github/workflows/issue-triage-label.yaml');

/** Extracts an embedded python3 heredoc from a named step in issue-queue-triage.md. */
function extractWorkflowPython(stepPattern) {
  const md = fs.readFileSync(path.join(root, '.github/workflows/issue-queue-triage.md'), 'utf8');
  const match = md.match(new RegExp(`${stepPattern}[\\s\\S]*?run: \\|\\n([\\s\\S]*?)\\n\\s+PY\\n`));
  assert.ok(match, `could not locate Python block for ${stepPattern} in issue-queue-triage.md`);
  const lines = match[1].split('\n');
  const pyStart = lines.findIndex(l => l.includes("python3 - <<'PY'"));
  assert.ok(pyStart >= 0, `could not locate python3 heredoc start for ${stepPattern}`);
  const bodyLines = lines.slice(pyStart + 1);
  const nonEmpty = bodyLines.filter(l => l.trim() !== '');
  const indent = Math.min(...nonEmpty.map(l => l.match(/^ */)[0].length));
  return bodyLines.map(l => l.slice(indent)).join('\n');
}

async function run({ number = 101, state = 'open', labels = [], pullRequest = false } = {}) {
  const added = [];
  const core = fakeCore();
  const github = {
    rest: {
      issues: {
        get: async a => {
          assert.equal(a.issue_number, number);
          return {
            data: {
              number,
              state,
              labels: labels.map(name => ({ name })),
              ...(pullRequest ? { pull_request: {} } : {}),
            },
          };
        },
        addLabels: async a => {
          added.push({ issue_number: a.issue_number, labels: a.labels });
        },
      },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: { issue: { number } },
  };
  await runScript(source, { github, core, context });
  return { added, log: core.log, failure: core.failure };
}

/** Runs the extracted queue-issue Python script against a stubbed `gh` CLI. */
// deleteBehavior maps an issue number to { label: '404' | 'fail' | 'lost' } for DELETE label calls.
function runQueueIssueScript({ liveIssues, selectedIds, items, failAddFor = [], deleteBehavior = {} }) {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'kyverno-triage-test-'));
  try {
    const factsFile = path.join(tmp, 'facts.json');
    const agentOutput = path.join(tmp, 'agent-output.json');
    const summaryFile = path.join(tmp, 'summary.md');
    const ghLog = path.join(tmp, 'gh-calls.log');
    const liveFile = path.join(tmp, 'live.json');
    const binDir = path.join(tmp, 'bin');
    fs.mkdirSync(binDir);

    fs.writeFileSync(factsFile, JSON.stringify(selectedIds.map(issue => ({ issue }))));
    fs.writeFileSync(agentOutput, JSON.stringify({ items }));
    fs.writeFileSync(liveFile, JSON.stringify(liveIssues));
    fs.writeFileSync(summaryFile, '');
    fs.writeFileSync(ghLog, '');

    const fakeGh = path.join(binDir, 'gh');
    fs.writeFileSync(
      fakeGh,
      `#!/usr/bin/env python3
import json, sys, urllib.parse
args = sys.argv[1:]
stdin_data = sys.stdin.read() if "--input" in args else None
with open(${JSON.stringify(ghLog)}, "a") as f:
    f.write(json.dumps({"args": args, "stdin": stdin_data}) + "\\n")
if args[0] == "api" and args[1].startswith("repos/") and "-X" not in args:
    n = args[1].rsplit("/", 1)[-1]
    with open(${JSON.stringify(liveFile)}) as f:
        live = json.load(f)
    if n not in live:
        sys.exit(1)
    print(json.dumps(live[n]))
elif args[:3] == ["api", "-X", "POST"] and args[3].endswith("/labels"):
    n = args[3].split("/")[-2]
    if n in ${JSON.stringify(failAddFor.map(String))}:
        sys.exit(1)
elif args[:3] == ["api", "-X", "DELETE"]:
    parts = args[3].split("/")
    n, label = parts[-3], urllib.parse.unquote(parts[-1])
    behavior = ${JSON.stringify(deleteBehavior)}.get(n, {}).get(label)
    if behavior == "lost":
        # The first DELETE commits but its response is lost; the retry then sees the label already gone.
        marker = ${JSON.stringify(ghLog)} + f".lost-{n}-{label}"
        import os
        if not os.path.exists(marker):
            open(marker, "w").close()
            sys.exit(1)
        behavior = "404"
    if behavior == "404":
        sys.stderr.write("gh: Label does not exist (HTTP 404)\\n")
        sys.exit(1)
    if behavior == "fail":
        sys.exit(1)
elif args[:2] == ["issue", "comment"]:
    pass
else:
    sys.exit(1)
`,
      { mode: 0o755 },
    );

    const pySource = extractWorkflowPython('- name: Label and comment');
    const stdout = execFileSync('python3', ['-c', pySource], {
      env: {
        ...process.env,
        PATH: `${binDir}:${process.env.PATH}`,
        GITHUB_REPOSITORY: 'kyverno/kyverno',
        FACTS_FILE: factsFile,
        GH_AW_AGENT_OUTPUT: agentOutput,
        GITHUB_STEP_SUMMARY: summaryFile,
        GH_AW_SAFE_OUTPUTS_STAGED: 'false',
      },
      encoding: 'utf8',
    });
    const calls = fs
      .readFileSync(ghLog, 'utf8')
      .trim()
      .split('\n')
      .filter(Boolean)
      .map(line => JSON.parse(line));
    const writes = calls
      .filter(c => c.args[0] === 'api' && ['POST', 'DELETE', 'PATCH', 'PUT'].includes(c.args[2]))
      .map(c => `${c.args[2]} ${decodeURIComponent(c.args[3])}${c.args[2] === 'POST' ? ` ${c.args[5]}` : ''}`);
    const comments = calls.filter(c => c.args[0] === 'issue' && c.args[1] === 'comment');
    const summary = fs.readFileSync(summaryFile, 'utf8');
    return { stdout, writes, comments, summary };
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
}

/** Runs the extracted facts issue-selection loop against stubbed GraphQL pages. */
function runFactsSelection({ pages, limit = 20 }) {
  const fullPy = extractWorkflowPython('- id: collect');
  const marker = '\n# Commits and tags only, no file contents.';
  const idx = fullPy.indexOf(marker);
  assert.ok(idx > 0, 'could not locate facts selection boundary');
  const selectionPy = fullPy.slice(0, idx).replace(/LIMIT = 20/, `LIMIT = ${limit}`)
    + '\nprint(json.dumps(todo))\n';

  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'kyverno-facts-test-'));
  try {
    const binDir = path.join(tmp, 'bin');
    const pagesFile = path.join(tmp, 'pages.json');
    fs.mkdirSync(binDir);
    fs.writeFileSync(pagesFile, JSON.stringify(pages));
    fs.writeFileSync(
      path.join(binDir, 'gh'),
      `#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
after = None
for i, a in enumerate(args):
    if a == "-f" and i + 1 < len(args) and args[i + 1].startswith("after="):
        after = args[i + 1].split("=", 1)[1]
with open(${JSON.stringify(pagesFile)}) as f:
    pages = json.load(f)
key = after or "FIRST"
print(json.dumps({"data": {"repository": {"issues": pages[key]}}}))
`,
      { mode: 0o755 },
    );
    const stdout = execFileSync('python3', ['-c', selectionPy], {
      env: {
        ...process.env,
        PATH: `${binDir}:${process.env.PATH}`,
        GITHUB_REPOSITORY: 'kyverno/kyverno',
      },
      encoding: 'utf8',
    });
    return JSON.parse(stdout);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
}

test('adds triage to an opened issue with no labels', async () => {
  const r = await run({ labels: [] });
  assert.deepEqual(r.added, [{ issue_number: 101, labels: ['triage'] }]);
});

test('adds triage to an opened issue created with non-triage labels only', async () => {
  const r = await run({ labels: ['bug', 'type:cli'] });
  assert.deepEqual(r.added, [{ issue_number: 101, labels: ['triage'] }]);
});

test('skips an issue that already has triage', async () => {
  const r = await run({ labels: ['bug', 'triage'] });
  assert.deepEqual(r.added, []);
});

test('skips an issue that already has a triage:* queue label', async () => {
  const r = await run({ labels: ['triage:decision'] });
  assert.deepEqual(r.added, []);
});

test('skips an issue that already has an exempt label', async () => {
  const config = JSON.parse(fs.readFileSync(path.join(root, '.github/issue-management.json'), 'utf8'));
  for (const label of config.exempt_labels) {
    const r = await run({ labels: [label] });
    assert.deepEqual(r.added, [], `expected exempt label ${label} to skip adding triage`);
  }
});

test('skips a closed issue or pull request', async () => {
  assert.deepEqual((await run({ state: 'closed', labels: [] })).added, []);
  assert.deepEqual((await run({ pullRequest: true, labels: [] })).added, []);
});

test('EXEMPT labels stay aligned across config and workflows', () => {
  const config = JSON.parse(fs.readFileSync(path.join(root, '.github/issue-management.json'), 'utf8'));
  const openedExemptMatches = [...source.matchAll(/EXEMPT = new Set\(\[([\s\S]*?)\]\)/g)];
  assert.equal(openedExemptMatches.length, 1);
  const openedExempt = [...openedExemptMatches[0][1].matchAll(/'([^']+)'/g)].map(m => m[1]);
  assert.deepEqual(openedExempt, config.exempt_labels);

  const triageMd = fs.readFileSync(path.join(root, '.github/workflows/issue-queue-triage.md'), 'utf8');
  const mdExemptMatches = [...triageMd.matchAll(/^\s*EXEMPT = (\[[^\]]+\])/gm)];
  assert.equal(mdExemptMatches.length, 2, 'expected EXEMPT list in both queue-issue and facts jobs');
  for (const match of mdExemptMatches) {
    assert.deepEqual(JSON.parse(match[1]), config.exempt_labels);
  }
});

test('queue-issue adds the queue label, then removes triage, and rolls back on failure', () => {
  const res = runQueueIssueScript({
    selectedIds: [10, 11, 12, 13, 14, 15, 16, 17],
    liveIssues: {
      10: { state: 'open', labels: [{ name: 'bug' }, { name: 'triage' }] },
      11: { state: 'open', labels: [{ name: 'bug' }] },
      12: { state: 'open', labels: [{ name: 'triage' }, { name: 'triage:custom' }] },
      13: { state: 'open', labels: [{ name: 'triage' }, { name: 'hold' }] },
      14: { state: 'open', labels: [{ name: 'triage' }] },
      15: { state: 'open', labels: [{ name: 'triage' }] },
      16: { state: 'open', labels: [{ name: 'triage' }] },
      17: { state: 'open', labels: [{ name: 'triage' }] },
    },
    items: [
      { type: 'queue_issue', issue: '10', queue: 'triage:needs-repro', reason: 'Repro needed.' },
      { type: 'queue_issue', issue: '11', queue: 'triage:decision', reason: 'Cleared meanwhile.' },
      { type: 'queue_issue', issue: '12', queue: 'triage:decision', reason: 'Has custom triage:* label.' },
      { type: 'queue_issue', issue: '13', queue: 'triage:decision', reason: 'Exempt meanwhile.' },
      { type: 'queue_issue', issue: '14', queue: 'triage:decision', reason: 'Add fails.' },
      { type: 'queue_issue', issue: '15', queue: 'triage:decision', reason: 'Triage removed after the read.' },
      { type: 'queue_issue', issue: '16', queue: 'triage:scope-review', reason: 'Remove fails.' },
      { type: 'queue_issue', issue: '17', queue: 'triage:decision', reason: 'Remove response lost.' },
    ],
    failAddFor: [14],
    deleteBehavior: {
      15: { triage: '404' },
      16: { triage: 'fail', 'triage:scope-review': 'fail' },
      17: { triage: 'lost' },
    },
  });

  assert.deepEqual(res.writes, [
    'POST repos/kyverno/kyverno/issues/10/labels labels[]=triage:needs-repro',
    'DELETE repos/kyverno/kyverno/issues/10/labels/triage',
    'POST repos/kyverno/kyverno/issues/14/labels labels[]=triage:decision',
    'POST repos/kyverno/kyverno/issues/15/labels labels[]=triage:decision',
    'DELETE repos/kyverno/kyverno/issues/15/labels/triage',
    'DELETE repos/kyverno/kyverno/issues/15/labels/triage:decision',
    'POST repos/kyverno/kyverno/issues/16/labels labels[]=triage:scope-review',
    'DELETE repos/kyverno/kyverno/issues/16/labels/triage',
    'DELETE repos/kyverno/kyverno/issues/16/labels/triage',
    'DELETE repos/kyverno/kyverno/issues/16/labels/triage:scope-review',
    'DELETE repos/kyverno/kyverno/issues/16/labels/triage:scope-review',
    'POST repos/kyverno/kyverno/issues/17/labels labels[]=triage:decision',
    'DELETE repos/kyverno/kyverno/issues/17/labels/triage',
    'DELETE repos/kyverno/kyverno/issues/17/labels/triage',
  ]);
  assert.deepEqual(res.comments.map(c => c.args[2]), ['10', '17']);
  assert.match(res.summary, /^## Queued 2 of 8 issues/m);
  assert.match(res.stdout, /- labelled #10 `triage:needs-repro`/);
  assert.match(res.stdout, /- skipped: #11 already left triage/);
  assert.match(res.stdout, /- skipped: #12 was queued or exempted meanwhile/);
  assert.match(res.stdout, /- skipped: #13 was queued or exempted meanwhile/);
  assert.match(res.stdout, /- skipped: #14 could not be labelled/);
  assert.match(res.stdout, /- skipped: #15 left triage meanwhile$/m);
  assert.match(res.stdout, /- skipped: #16 could not leave triage; `triage:scope-review` could not be removed again/);
  assert.match(res.stdout, /- labelled #17 `triage:decision`/);
});
test('facts paginates past triage:* and exempt issues without starving eligible issues', () => {
  const mkNode = (number, labels) => ({
    number,
    title: `Issue ${number}`,
    body: '',
    createdAt: '2026-12-23T00:00:00Z',
    labels: { nodes: labels.map(name => ({ name })) },
  });
  const todo = runFactsSelection({
    limit: 2,
    pages: {
      FIRST: {
        pageInfo: { hasNextPage: true, endCursor: 'PAGE2' },
        nodes: [
          mkNode(1, ['triage', 'triage:custom']),
          mkNode(2, ['triage', 'hold']),
          mkNode(3, ['triage', 'bug']),
        ],
      },
      PAGE2: {
        pageInfo: { hasNextPage: false, endCursor: null },
        nodes: [
          mkNode(4, ['triage', 'enhancement']),
          mkNode(5, ['triage']),
        ],
      },
    },
  });
  assert.deepEqual(todo.map(i => i.number), [3, 4]);
});
