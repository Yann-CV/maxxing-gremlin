#!/usr/bin/env node

const { spawn } = require('node:child_process');
const { constants } = require('node:os');
const { join } = require('node:path');

const platform = process.platform === 'win32' ? 'windows' : process.platform;
const arch = process.arch === 'x64' ? 'amd64' : process.arch;
const filename = platform === 'windows' ? 'gremlin.exe' : 'gremlin';
const binary = join(__dirname, 'dist', `${platform}-${arch}`, filename);
const args = process.argv.slice(2);
const env = args[0] === 'uninstall'
  ? { ...process.env, GREMLIN_NPM_PACKAGE: require('../package.json').name }
  : process.env;
const child = spawn(binary, args, { stdio: 'inherit', env });

if (process.platform !== 'win32') {
  process.on('SIGINT', () => child.kill('SIGINT'));
  process.on('SIGTERM', () => child.kill('SIGTERM'));
}

child.once('error', (error) => {
  console.error(`Could not start Gremlin for ${process.platform}/${process.arch}: ${error.message}`);
  process.exitCode = 1;
});

child.once('exit', (code, signal) => {
  process.exitCode = code ?? 128 + (constants.signals[signal] ?? 0);
});
