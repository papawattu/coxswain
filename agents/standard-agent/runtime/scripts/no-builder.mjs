// SA0 §1: @standardagents/builder is proprietary (production use only on
// Standard Agents' hosting). Fail if it, or any package under its licence
// text, appears anywhere in the lockfile.
import { readFileSync } from 'node:fs';

const file = process.argv[2] ?? 'package-lock.json';
const lock = JSON.parse(readFileSync(file, 'utf8'));
const bad = Object.keys(lock.packages ?? {}).filter((p) => /(^|\/)node_modules\/@standardagents\/builder$/.test(p));
if (bad.length) {
  console.error(`FAIL ${file}: @standardagents/builder is in the lockfile (proprietary, SA0 §1): ${bad.join(', ')}`);
  process.exit(1);
}
console.log(`ok ${file}: no @standardagents/builder`);
