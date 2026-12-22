// Guards contracts/http (slice g): a v1 schema may only gain an optional field, or change its
// prose (title, description, examples). Anything else (a field removed, renamed, retyped or made
// required, a stricter or looser rule, a file removed) belongs in a v2 file beside v1. The options
// of a `oneOf` are compared one by one, in order, by the same rule: none added, removed or moved.
//
//   node contracts/tools/http-compat.mjs origin/main   # compare the working tree with a git ref
//
// No dependencies: Node 22 and git.
import { execFileSync } from 'node:child_process';
import { readFileSync, readdirSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

const PROSE = new Set(['title', 'description', 'examples', '$comment']);

/** Every change from `before` to `after` that is not backward compatible, as JSON pointers. */
export function breakingChanges(before, after, at = '') {
  if (Array.isArray(before) || Array.isArray(after)) {
    return JSON.stringify(before) === JSON.stringify(after) ? [] : [`${at || '/'}: changed`];
  }
  if (!isObject(before) || !isObject(after)) {
    return before === after ? [] : [`${at || '/'}: ${JSON.stringify(before)} → ${JSON.stringify(after)}`];
  }
  const out = [];
  for (const key of new Set([...Object.keys(before), ...Object.keys(after)])) {
    if (PROSE.has(key)) continue;
    const path = `${at}/${key}`;
    if (key === 'properties' && isObject(before[key]) && isObject(after[key])) {
      const required = new Set(after.required ?? []);
      for (const name of new Set([...Object.keys(before[key]), ...Object.keys(after[key])])) {
        if (!(name in after[key])) out.push(`${path}/${name}: removed`);
        else if (!(name in before[key])) {
          if (required.has(name)) out.push(`${path}/${name}: added as required`);
        } else out.push(...breakingChanges(before[key][name], after[key][name], `${path}/${name}`));
      }
    } else if (key === 'oneOf' && sameLength(before[key], after[key])) {
      before[key].forEach((option, i) => out.push(...breakingChanges(option, after[key][i], `${path}/${i}`)));
    } else if (!(key in after)) out.push(`${path}: removed`);
    else if (!(key in before)) out.push(`${path}: added`);
    else out.push(...breakingChanges(before[key], after[key], path));
  }
  return out;
}

const sameLength = (a, b) => Array.isArray(a) && Array.isArray(b) && a.length === b.length;
const isObject = (v) => typeof v === 'object' && v !== null && !Array.isArray(v);

function main(ref) {
  const dir = 'contracts/http';
  let listed;
  try {
    listed = execFileSync('git', ['ls-tree', '--name-only', `${ref}:${dir}`], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] });
  } catch {
    console.log(`${ref} has no ${dir} yet: nothing to compare`);
    return;
  }
  const now = new Set(readdirSync(dir));
  let failed = false;
  for (const file of listed.split('\n').filter((f) => /\.v1\.schema\.json$/.test(f))) {
    const before = JSON.parse(execFileSync('git', ['show', `${ref}:${dir}/${file}`], { encoding: 'utf8' }));
    const problems = now.has(file)
      ? breakingChanges(before, JSON.parse(readFileSync(`${dir}/${file}`, 'utf8')))
      : ['the file was removed'];
    for (const p of problems) console.error(`${dir}/${file} ${p}`);
    failed ||= problems.length > 0;
  }
  if (failed) {
    console.error('A v1 contract may only gain optional fields: put the change in a v2 file beside v1.');
    process.exit(1);
  }
  console.log(`contracts/http v1 files are backward compatible with ${ref}`);
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) main(process.argv[2] ?? 'origin/main');
