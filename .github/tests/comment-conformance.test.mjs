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

function checkoutBlocks(workflow) {
  const lines = workflow.split('\n');
  const blocks = [];
  for (let i = 0; i < lines.length; i += 1) {
    if (!/^\s*(?:-\s+)?uses:\s+actions\/checkout@/.test(lines[i])) continue;
    let end = i + 1;
    while (end < lines.length && !/^\s{2,6}-\s+/.test(lines[end]) && !/^  [\w-]+:$/.test(lines[end])) {
      end += 1;
    }
    blocks.push(lines.slice(i, end).join('\n'));
  }
  return blocks;
}

test('comment-triggered PR code runs without repository permissions or GITHUB_TOKEN', () => {
  for (const name of ['images', 'cli', 'conformance-tests']) {
    const body = job(commentWorkflow, name);
    assert.match(body, /^\s*permissions: \{\}/m);
    assert.doesNotMatch(body, /secrets\.GITHUB_TOKEN|github\.token/);
  }
  for (const name of ['images', 'cli']) {
    const checkouts = checkoutBlocks(job(commentWorkflow, name));
    assert.ok(checkouts.length > 0, `expected checkout step in ${name}`);
    for (const block of checkouts) {
      assert.match(block, /^\s+persist-credentials:\s+false\s*$/m, `expected persist-credentials: false in ${name} checkout`);
    }
  }
  assert.match(job(commentWorkflow, 'conformance-tests'), /use-github-token: false/);

  assert.match(conformanceWorkflow, /use-github-token:\n\s+description: Pass the workflow token to conformance tests\n\s+type: boolean\n\s+default: true/);

  const conformanceCheckouts = checkoutBlocks(conformanceWorkflow);
  assert.ok(conformanceCheckouts.length > 0, 'expected checkout steps in tests-conformance.yaml');
  for (const block of conformanceCheckouts) {
    assert.match(block, /^\s+persist-credentials:\s+false\s*$/m, 'every checkout in tests-conformance.yaml must set persist-credentials: false');
  }

  const gatedExpr = "${{ inputs.use-github-token && secrets.GITHUB_TOKEN || '' }}";
  const tokenLines = conformanceWorkflow
    .split('\n')
    .filter(line => !/^\s*#/.test(line) && (/(secrets\.GITHUB_TOKEN|github\.token)/.test(line) || /^\s+(?:token|GITHUB_TOKEN):/.test(line)));
  assert.ok(tokenLines.some(line => /^\s+token:/.test(line)), 'expected gated token: mappings');
  assert.ok(tokenLines.some(line => /^\s+GITHUB_TOKEN:/.test(line)), 'expected gated GITHUB_TOKEN: env mapping');
  for (const line of tokenLines) {
    const trimmed = line.trim();
    assert.ok(
      trimmed === `token: ${gatedExpr}` || trimmed === `GITHUB_TOKEN: ${gatedExpr}`,
      `every token delivery site in tests-conformance.yaml must be gated by inputs.use-github-token, got: ${trimmed}`,
    );
  }
});
