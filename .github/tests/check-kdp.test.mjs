// Tests for the script of .github/workflows/check-kdp.yaml.
// Run with: node .github/tests/check-kdp.test.mjs
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fakeCore, inlineScript, runScript } from './inline-script.mjs';

const source = inlineScript('.github/workflows/check-kdp.yaml');

const ROOT = 'docs/dev/kdp';
const readme = (n, extra = {}) => {
  const fields = {
    kdp: String(n),
    issue: `https://github.com/kyverno/kyverno/issues/${n}`,
    authors: '\n  - "@alice"',
    title: 'A proposal',
    status: 'draft',
    created: '2026-12-01',
    updated: '2026-12-02',
    supersedes: '[]',
    superseded_by: '',
    prs: '[]',
    ...extra,
  };
  const body = Object.entries(fields)
    .filter(([, v]) => v !== undefined)
    .map(([k, v]) => `${k}:${v === '' || v.startsWith('\n') ? '' : ' '}${v}`)
    .join('\n');
  return `---\n${body}\n---\n\n# KDP ${n}\n`;
};
const issue = (n, labels = ['kdp-required'], extra = {}) => ({ number: n, state: 'open', labels: labels.map(name => ({ name })), ...extra });

/**
 * @param files    pull request files: { filename, status, previous_filename? }
 * @param contents path -> README text at the head commit (missing: 404)
 * @param issues   number -> issue (missing: 404)
 */
async function run({ files = [], contents = {}, issues = {}, base = {}, labels = [], events = [], now = null }) {
  const core = fakeCore();
  const reads = [];
  const github = {
    paginate: async (fn, args) => (await fn(args)).data,
    rest: {
      pulls: {
        listFiles: async a => {
          assert.equal(a.pull_number, 7);
          return { data: files };
        },
      },
      repos: {
        getContent: async a => {
          if (a.ref === 'basesha') {
            assert.equal(a.owner, 'kyverno');
            if (!(a.path in base)) throw Object.assign(new Error('Not Found'), { status: 404 });
            return { data: { content: Buffer.from(base[a.path]).toString('base64'), encoding: 'base64' } };
          }
          assert.equal(a.ref, 'headsha');
          assert.equal(a.owner, 'fork');
          reads.push(a.path);
          if (!(a.path in contents)) throw Object.assign(new Error('Not Found'), { status: 404 });
          return { data: { content: Buffer.from(contents[a.path]).toString('base64'), encoding: 'base64' } };
        },
      },
      issues: {
        listEvents: async a => {
          assert.equal(a.issue_number, 7);
          return { data: events };
        },
        get: async a => {
          if (!issues[a.issue_number]) throw Object.assign(new Error('Not Found'), { status: 404 });
          return { data: issues[a.issue_number] };
        },
      },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: { pull_request: { number: 7, labels: labels.map(name => ({ name })), base: { sha: 'basesha' }, head: { sha: 'headsha', repo: { name: 'kyverno', owner: { login: 'fork' } } } } },
  };
  const realNow = Date.now;
  if (now !== null) Date.now = () => now;
  try {
    await runScript(source, { github, context, core, Buffer });
  } finally {
    Date.now = realNow;
  }
  return { core, reads };
}

const added = filename => ({ filename, status: 'added' });
const modified = filename => ({ filename, status: 'modified' });
const path = (folder, file = 'README.md') => `${ROOT}/${folder}/${file}`;

test('no KDP files passes without reading anything', async () => {
  const { core, reads } = await run({ files: [modified('pkg/engine/x.go'), added('docs/dev/api/README.md')] });
  assert.equal(core.failure, null);
  assert.deepEqual(reads, []);
});

test('new KDP with a labelled issue passes', async () => {
  const p = path('123-my-idea');
  const { core } = await run({
    files: [added(p), added(path('123-my-idea', 'diagram.png'))],
    contents: { [p]: readme(123) },
    issues: { 123: issue(123) },
  });
  assert.equal(core.failure, null);
});

test('new KDP with an unlabelled issue fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123) }, issues: { 123: issue(123, ['enhancement']) } });
  assert.match(core.failure, /does not have the kdp-required label/);
});

test('new KDP whose number is a pull request fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({
    files: [added(p)], contents: { [p]: readme(123) },
    issues: { 123: issue(123, ['kdp-required'], { pull_request: { url: 'x' } }) },
  });
  assert.match(core.failure, /is a pull request/);
});

test('new KDP whose issue does not exist fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123) } });
  assert.match(core.failure, /does not exist/);
});

test('a new KDP whose issue is closed fails', async () => {
  const p = `${ROOT}/123-idea/README.md`;
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123) }, issues: { 123: issue(123, ['kdp-required'], { state: 'closed' }) } });
  assert.match(core.failure, /issue #123 is closed/);
});

test('missing title or bad dates fail', async () => {
  const p = `${ROOT}/123-idea/README.md`;
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123, { title: undefined, created: '12/01/2026', updated: undefined }) }, issues: { 123: issue(123) } });
  assert.match(core.failure, /title must be a non-empty string/);
  assert.match(core.failure, /created must be a date/);
  assert.match(core.failure, /updated must be a date/);
});

test('bad folder names fail', async () => {
  for (const folder of ['my-idea', '123_my_idea', '123-My-Idea', '0123-idea', '123']) {
    const { core } = await run({ files: [added(path(folder))] });
    assert.match(core.failure, /folder name must be/, folder);
  }
});

test('kdp or issue not matching the folder fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(124) }, issues: { 123: issue(123) } });
  assert.match(core.failure, /kdp must be 123/);
  assert.match(core.failure, /issue must be https:\/\/github.com\/kyverno\/kyverno\/issues\/123/);
});

test('an unknown status fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123, { status: 'done' }) }, issues: { 123: issue(123) } });
  assert.match(core.failure, /status must be one of/);
});

test('missing authors fail', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123, { authors: '[]' }) }, issues: { 123: issue(123) } });
  assert.match(core.failure, /authors must be a non-empty list/);
});

test('inline author list and quoted values are accepted', async () => {
  const p = path('123-my-idea');
  const { core } = await run({
    files: [added(p)],
    contents: { [p]: readme(123, { authors: '["@alice", "@bob"]', status: '"proposed"', superseded_by: 'null' }) },
    issues: { 123: issue(123) },
  });
  assert.equal(core.failure, null);
});

test('missing front matter fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: '# KDP 123\n' }, issues: { 123: issue(123) } });
  assert.match(core.failure, /does not start with YAML front matter/);
});

test('unclosed front matter fails', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: '---\nkdp: 123\n# body\n' }, issues: { 123: issue(123) } });
  assert.match(core.failure, /not closed/);
});

test('a KDP folder without README.md fails', async () => {
  const { core } = await run({ files: [added(path('123-my-idea', 'notes.md'))], issues: { 123: issue(123) } });
  assert.match(core.failure, /needs a README.md/);
});

test('changing an existing KDP does not need the label', async () => {
  const p = path('123-my-idea');
  const { core } = await run({
    files: [modified(p), added(path('123-my-idea', 'appendix.md'))],
    contents: { [p]: readme(123, { status: 'implemented' }) },
    base: { [p]: readme(123, { status: 'implementing' }) },
    issues: { 123: issue(123, []) },
  });
  assert.equal(core.failure, null);
});

test('changing an existing KDP still checks the front matter', async () => {
  const p = path('123-my-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'shipped' }) } });
  assert.match(core.failure, /status must be one of/);
});

test('the process README and the template are exempt', async () => {
  const { core, reads } = await run({
    files: [modified(`${ROOT}/README.md`), modified(path('0000-template')), added(path('0000-template', 'x.png'))],
  });
  assert.equal(core.failure, null);
  assert.deepEqual(reads, []);
});

test('a stray file directly under docs/dev/kdp fails', async () => {
  const { core } = await run({ files: [added(`${ROOT}/my-idea.md`)] });
  assert.match(core.failure, /files directly in docs\/dev\/kdp\/ other than README.md/);
});

test('removed KDP files are ignored', async () => {
  const { core } = await run({ files: [{ filename: path('123-old'), status: 'removed' }] });
  assert.equal(core.failure, null);
});

test('renaming into a new folder counts as a new KDP', async () => {
  const p = path('123-my-idea');
  const files = [{ filename: p, status: 'renamed', previous_filename: 'docs/dev/proposals/my-idea.md' }];
  const unlabelled = await run({ files, contents: { [p]: readme(123) }, issues: { 123: issue(123, []) } });
  assert.match(unlabelled.core.failure, /does not have the kdp-required label/);
  const labelled = await run({ files, contents: { [p]: readme(123) }, issues: { 123: issue(123) } });
  assert.equal(labelled.core.failure, null);
});

test('renaming within a KDP folder does not count as new', async () => {
  const p = path('123-my-idea');
  const files = [{ filename: p, status: 'renamed', previous_filename: path('123-my-idea', 'draft.md') }];
  const { core } = await run({ files, contents: { [p]: readme(123) }, issues: { 123: issue(123, []) } });
  assert.equal(core.failure, null);
});

test('all problems are reported together', async () => {
  const p = path('123-my-idea');
  const { core } = await run({
    files: [added(p), added(`${ROOT}/stray.md`), added(path('bad'))],
    contents: { [p]: readme(123) },
    issues: { 123: issue(123, []) },
  });
  assert.match(core.failure, /found 3 problem/);
});

test('API errors other than not found are thrown', async () => {
  const p = path('123-my-idea');
  const core = fakeCore();
  const github = {
    paginate: async (fn, args) => (await fn(args)).data,
    rest: {
      pulls: { listFiles: async () => ({ data: [added(p)] }) },
      repos: { getContent: async () => ({ data: { content: Buffer.from(readme(123)).toString('base64'), encoding: 'base64' } }) },
      issues: { get: async () => { throw Object.assign(new Error('Bad Gateway'), { status: 502 }); } },
    },
  };
  const context = {
    repo: { owner: 'kyverno', repo: 'kyverno' },
    payload: { pull_request: { number: 7, head: { sha: 's', repo: { name: 'kyverno', owner: { login: 'kyverno' } } } } },
  };
  await assert.rejects(runScript(source, { github, context, core, Buffer }), /Bad Gateway/);
});

const NOW = Date.parse('2026-12-20T00:00:00Z');
const daysAgo = d => new Date(NOW - d * 24 * 60 * 60 * 1000).toISOString();
const fcp = d => ({ event: 'labeled', label: { name: 'final-comment-period' }, created_at: daysAgo(d) });

test('accepting a KDP without the final-comment-period label fails', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'accepted' }) }, base: { [p]: readme(123, { status: 'proposed' }) }, now: NOW });
  assert.match(core.failure, /doesn't have the final-comment-period label/);
});

test('accepting a KDP before the final comment period ends fails', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'accepted' }) }, base: { [p]: readme(123, { status: 'proposed' }) },
    labels: ['final-comment-period'], events: [fcp(3)], now: NOW });
  assert.match(core.failure, /final comment period ends at 2026-12-24 00:00 UTC/);
});

test('accepting a KDP after seven days of final comment period passes', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'accepted' }) }, base: { [p]: readme(123, { status: 'proposed' }) },
    labels: ['final-comment-period'], events: [fcp(10), fcp(8)], now: NOW });
  assert.equal(core.failure, null);
});

test('the latest final-comment-period label restarts the period', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'accepted' }) }, base: { [p]: readme(123, { status: 'proposed' }) },
    labels: ['final-comment-period'], events: [fcp(10), fcp(1)], now: NOW });
  assert.match(core.failure, /final comment period ends/);
});

test('a new KDP added as accepted needs the final comment period', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [added(p)], contents: { [p]: readme(123, { status: 'accepted' }) }, issues: { 123: issue(123) }, now: NOW });
  assert.match(core.failure, /final-comment-period/);
});

test('skipping straight to implemented also needs the final comment period', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'implemented' }) }, base: { [p]: readme(123, { status: 'draft' }) }, now: NOW });
  assert.match(core.failure, /status changes to implemented/);
});

test('moving an accepted KDP to implementing needs no new final comment period', async () => {
  const p = path('123-idea');
  const { core } = await run({ files: [modified(p)], contents: { [p]: readme(123, { status: 'implementing' }) }, base: { [p]: readme(123, { status: 'accepted' }) }, now: NOW });
  assert.equal(core.failure, null);
});

test('AGENTS.md directly under docs/dev/kdp is allowed', async () => {
  const { core } = await run({ files: [added(`${ROOT}/AGENTS.md`)] });
  assert.equal(core.failure, null);
});
