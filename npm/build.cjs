const { execFileSync } = require('node:child_process');
const { mkdirSync } = require('node:fs');
const { join } = require('node:path');

const root = join(__dirname, '..');

try {
  for (const GOOS of ['darwin', 'linux', 'windows']) {
    for (const GOARCH of ['amd64', 'arm64']) {
      const target = join(__dirname, 'dist', `${GOOS}-${GOARCH}`);
      const filename = GOOS === 'windows' ? 'gremlin.exe' : 'gremlin';
      mkdirSync(target, { recursive: true });
      console.log(`Building Gremlin for ${GOOS}/${GOARCH}`);
      execFileSync('go', [
        'build', '-trimpath', '-ldflags=-s -w', '-o', join(target, filename), './cmd/gremlin',
      ], {
        cwd: root,
        env: { ...process.env, GOOS, GOARCH, CGO_ENABLED: '0' },
        stdio: 'inherit',
      });
    }
  }
} catch (error) {
  console.error(`Could not build the Gremlin npm package: ${error.message}`);
  process.exitCode = error.status ?? 1;
}
