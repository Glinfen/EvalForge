"""Browser acceptance against an isolated PostgreSQL URL, never application .env.

Requires a built web/dist, installed Playwright browser and Go. Database helper
creates/drops a unique schema; this script owns and stops only its fixture.
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import time
import uuid

ROOT = Path(__file__).resolve().parents[1]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--run', default='')
    args = parser.parse_args()
    if not os.environ.get('ACP_TEST_DATABASE_URL'):
        raise SystemExit('Set ACP_TEST_DATABASE_URL to an isolated test database; .env is not read.')
    evidence = ROOT / 'build' / 'vnext' / ('web-' + uuid.uuid4().hex[:10])
    evidence.mkdir(parents=True)
    ready = evidence / 'ready.json'
    env = {**os.environ, 'ACP_BROWSER_READY': str(ready), 'GIN_MODE': 'release'}
    go = os.environ.get('ACP_WEB_GO') or shutil.which('go')
    npm = shutil.which('npm.cmd' if os.name == 'nt' else 'npm')
    if not go or not npm:
        raise SystemExit('Go and npm must be available')
    binary = evidence / ('fixture.test.exe' if os.name == 'nt' else 'fixture.test')
    # Run the test binary directly so the fallback termination always owns the
    # HTTP fixture, rather than leaving a child of `go test` listening behind.
    subprocess.run([go, 'test', '-tags=integration', '-c', '-o', str(binary), './internal/api'], cwd=ROOT, env=env, check=True, timeout=180)
    code = 1
    with (evidence / 'fixture.log').open('w') as log:
        server = subprocess.Popen([str(binary), '-test.v', '-test.run=^TestBrowserFixture$'], cwd=ROOT / 'internal/api', env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            deadline = time.monotonic() + 120
            while not ready.exists():
                if server.poll() is not None or time.monotonic() > deadline:
                    raise RuntimeError('HTTP fixture did not start; see ' + str(evidence))
                time.sleep(.2)
            env['ACP_BROWSER_URL'] = json.loads(ready.read_text(encoding='utf-8'))['url']
            command = [npm, 'run', 'test:e2e', '--']
            if args.run:
                command.extend(['--grep', args.run])
            code = subprocess.run(command, cwd=ROOT / 'web', env=env, timeout=180).returncode
        finally:
            Path(str(ready) + '.done').write_text('done')
            try:
                server.wait(timeout=20)
            except subprocess.TimeoutExpired:
                server.terminate()
                server.wait(timeout=10)
            result = ROOT / 'web/test-results/results.json'
            if result.exists():
                shutil.copyfile(result, evidence / 'results.json')
            (evidence / 'verification.json').write_text(json.dumps({'browser_exit': code, 'fixture_exit': server.returncode, 'real_model': False}, indent=2))
            binary.unlink(missing_ok=True)
    print('Evidence:', evidence)
    raise SystemExit(code or server.returncode)


if __name__ == '__main__':
    main()
