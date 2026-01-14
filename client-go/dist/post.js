// Minimal wrapper to invoke Go binary for post entry
const { spawnSync } = require('child_process');
const path = require('path');
const core = require('@actions/core');

const binary = path.join(__dirname, 'client-go');
const result = spawnSync(binary, ['post'], {
  stdio: 'inherit',
  env: process.env,
});

if (result.error) {
  core.warning(`Failed to execute binary: ${result.error.message}`);
} else if (result.status !== 0) {
  core.warning(`Binary exited with code: ${result.status}`);
}
