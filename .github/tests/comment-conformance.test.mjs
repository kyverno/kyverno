import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const read = file => fs.readFileSync(path.join(root, file), 'utf8');
const commentWorkflow = read('.github/workflows/comment-conformance.yaml');
const conformanceWorkflow = read('.github/workflows/tests-conformance.yaml');

function job(workflow, name) {
  const lines = workflow.split('\n');
  const start = lines.findIndex(line => line === `  ${name}:`);
  assert.ok(start >= 0, `missing job ${name}`);
  const end = lines.findIndex((line, index) => index > start && /^  [\w-]+:$/.test(line));
  return lines.slice(start, end < 0 ? lines.length : end).join('\n');
}

test('comment-triggered PR code runs without repository permissions or GITHUB_TOKEN', () => {
  for (const name of ['images', 'cli', 'conformance-tests']) {
    assert.match(job(commentWorkflow, name), /^\s*permissions: \{\}/m);
  }
  assert.match(job(commentWorkflow, 'conformance-tests'), /use-github-token: false/);

  assert.match(conformanceWorkflow, /use-github-token:\n\s+description: Pass the workflow token to conformance tests\n\s+type: boolean\n\s+default: true/);
  assert.ok(
    conformanceWorkflow.includes("inputs.use-github-token && secrets.GITHUB_TOKEN || ''"),
    'the workflow must pass the token only when explicitly enabled',
  );
  assert.doesNotMatch(conformanceWorkflow, /^\s+token: \$\{\{ secrets\.GITHUB_TOKEN \}\}/m);
});
