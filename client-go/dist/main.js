// Minimal wrapper to invoke Go binary for main entry
const { spawnSync } = require('child_process');
const path = require('path');
const core = require('@actions/core');

const binary = path.join(__dirname, 'client-go');
const result = spawnSync(binary, ['main'], {
  stdio: 'inherit',
  env: process.env,
});

if (result.error) {
  core.setFailed(`Failed to execute binary: ${result.error.message}`);
} else if (result.status !== 0) {
  process.exit(result.status);
}
