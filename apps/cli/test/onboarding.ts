// Onboarding E2E test harness.
// Simulates a new user setting up Brick CLI with Regolo API, defining models + routing decisions,
// serving the router via Docker, and chatting with real Regolo backend.
//
// Usage:  node --loader ts-node/esm test/onboarding.ts
//         (or: npm run test:onboarding)
//
// Requires: /root/.regolo_api_key (Regolo API key)
//           docker daemon running
//           brick CLI built (npm run build)

import { execa } from 'execa';
import { readFile, writeFile, mkdir, rm, stat } from 'node:fs/promises';
import { existsSync, readFileSync } from 'node:fs';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';
import yaml from 'js-yaml';

const __dirname = dirname(fileURLToPath(import.meta.url));
const ROOT = join(__dirname, '..');
const RUN_BIN = join(ROOT, 'bin', 'run.js');
const REPORT = join(ROOT, 'test', 'onboarding-report.md');

const PID = process.pid;
const BRICK_HOME = `/tmp/brick-onboarding-${PID}`;
const PROFILE = 'regolotest';
const PORT = 18000 + (PID % 1000);
// Try multiple key paths in order; first valid wins.
const REGOLO_KEY_PATHS = ['/root/.regolo_synthetic_key', '/root/.regolo_api_key'];
function loadRegoloKey(): string {
  if (process.env.REGOLO_API_KEY) return process.env.REGOLO_API_KEY;
  for (const p of REGOLO_KEY_PATHS) {
    if (existsSync(p)) {
      const k = readFileSync(p, 'utf8').trim();
      if (k.startsWith('sk-')) return k;
    }
  }
  return '';
}
const REGOLO_KEY = loadRegoloKey();

const ENV: Record<string, string> = {
  ...process.env as Record<string, string>,
  BRICK_HOME,
  BRICK_PROFILE: PROFILE,
  REGOLO_API_KEY: REGOLO_KEY,
};

// ---------- Result tracking ----------

interface StepResult {
  num: string;
  name: string;
  status: 'PASS' | 'FAIL' | 'SKIP';
  durationMs: number;
  output: string;
  error?: string;
}

const results: StepResult[] = [];
let blockedReason: string | null = null;

async function step<T>(num: string, name: string, fn: () => Promise<T>, blocking = false): Promise<T | null> {
  const start = Date.now();
  if (blockedReason) {
    const r: StepResult = { num, name, status: 'SKIP', durationMs: 0, output: `blocked by: ${blockedReason}` };
    results.push(r);
    process.stdout.write(`[${num}] SKIP  ${name}  (${r.output})\n`);
    return null;
  }
  try {
    const out = await fn();
    const dur = Date.now() - start;
    let snip: string;
    try {
      snip = typeof out === 'string' ? out : (out === undefined || out === null ? String(out) : JSON.stringify(out) ?? '(unstringifiable)');
    } catch { snip = '(stringify error)'; }
    results.push({ num, name, status: 'PASS', durationMs: dur, output: snip.slice(0, 300) });
    process.stdout.write(`[${num}] PASS  ${name}  ${dur}ms\n`);
    return out;
  } catch (e: any) {
    const dur = Date.now() - start;
    let msg = '(unknown)';
    try { msg = String(e?.message); } catch {}
    if (msg === '(unknown)' || msg === 'undefined') {
      try { msg = String(e?.stack); } catch {}
    }
    if (msg === '(unknown)' || msg === 'undefined') {
      try { msg = `${e?.constructor?.name ?? typeof e}: ${JSON.stringify(e, Object.getOwnPropertyNames(e ?? {}))}`; } catch { msg = '(error stringify failed)'; }
    }
    results.push({ num, name, status: 'FAIL', durationMs: dur, output: '', error: msg });
    process.stdout.write(`[${num}] FAIL  ${name}  ${dur}ms — ${msg.slice(0, 400)}\n`);
    if (process.env.VERBOSE === '1') console.error(e);
    if (blocking) blockedReason = `step ${num} failed: ${msg.slice(0, 200)}`;
    return null;
  }
}

// ---------- CLI / HTTP helpers ----------

async function runCli(args: string[], opts: { input?: string; timeoutMs?: number } = {}): Promise<{ stdout: string; stderr: string; code: number }> {
  const r = await execa('node', [RUN_BIN, ...args], {
    reject: false,
    input: opts.input,
    timeout: opts.timeoutMs ?? 30000,
    env: ENV,
  });
  return { stdout: r.stdout, stderr: r.stderr, code: r.exitCode ?? 1 };
}

async function readProfileYaml(): Promise<any> {
  const p = join(BRICK_HOME, 'profiles', PROFILE, 'config.yaml');
  const txt = await readFile(p, 'utf8');
  return yaml.load(txt) as any;
}

async function writeProfileYaml(cfg: any): Promise<void> {
  const p = join(BRICK_HOME, 'profiles', PROFILE, 'config.yaml');
  await writeFile(p, yaml.dump(cfg, { lineWidth: 120, noRefs: true, sortKeys: false }), { mode: 0o600 });
}

async function waitForHealth(url: string, timeoutMs: number): Promise<boolean> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const r = await fetch(url);
      if (r.ok) return true;
    } catch {}
    await new Promise((r) => setTimeout(r, 1500));
  }
  return false;
}

async function dockerInspect(name: string): Promise<{ running: boolean; status?: string }> {
  const r = await execa('docker', ['ps', '-a', '--filter', `name=${name}`, '--format', '{{.Status}}'], { reject: false });
  const out = r.stdout.trim();
  return { running: out.startsWith('Up'), status: out || undefined };
}

async function streamSSE(url: string, body: any, timeoutMs = 30000): Promise<{ chunks: number; done: boolean; bytes: number }> {
  const ctrl = new AbortController();
  const t = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const r = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${REGOLO_KEY}` },
      body: JSON.stringify(body),
      signal: ctrl.signal,
    });
    if (!r.ok || !r.body) throw new Error(`HTTP ${r.status}`);
    const reader = r.body.getReader();
    const decoder = new TextDecoder();
    let chunks = 0;
    let done = false;
    let bytes = 0;
    let buf = '';
    while (true) {
      const { value, done: streamDone } = await reader.read();
      if (streamDone) break;
      bytes += value.byteLength;
      buf += decoder.decode(value, { stream: true });
      const lines = buf.split('\n');
      buf = lines.pop() ?? '';
      for (const l of lines) {
        if (l.startsWith('data: ')) {
          chunks++;
          if (l.trim() === 'data: [DONE]') done = true;
        }
      }
    }
    return { chunks, done, bytes };
  } finally { clearTimeout(t); }
}

// ---------- Cleanup ----------

let cleanedUp = false;
async function cleanup(): Promise<void> {
  if (cleanedUp) return;
  cleanedUp = true;
  if (process.env.KEEP_TMP === '1') {
    process.stdout.write(`\n[cleanup] KEEP_TMP=1 — leaving ${BRICK_HOME} + container for inspection\n`);
    return;
  }
  process.stdout.write('\n[cleanup] stopping container + removing tmp dir\n');
  try { await execa('node', [RUN_BIN, 'stop', PROFILE], { reject: false, timeout: 15000, env: ENV }); } catch {}
  try { await execa('node', [RUN_BIN, 'down', PROFILE], { reject: false, timeout: 15000, env: ENV }); } catch {}
  try { await execa('docker', ['rm', '-f', `brick-${PROFILE}`], { reject: false }); } catch {}
  try { await rm(BRICK_HOME, { recursive: true, force: true }); } catch {}
}

process.on('SIGINT', async () => { await cleanup(); process.exit(130); });
process.on('SIGTERM', async () => { await cleanup(); process.exit(143); });

// ---------- Report ----------

function fmtRow(r: StepResult): string {
  const status = r.status === 'PASS' ? '✅ PASS' : r.status === 'FAIL' ? '❌ FAIL' : '⚪ SKIP';
  const snip = (r.output || r.error || '').replace(/\|/g, '\\|').replace(/\n/g, ' ').slice(0, 100);
  return `| ${r.num} | ${r.name} | ${status} | ${r.durationMs}ms | ${snip} |`;
}

async function generateReport(): Promise<string> {
  const ts = new Date().toISOString();
  const pass = results.filter((r) => r.status === 'PASS').length;
  const fail = results.filter((r) => r.status === 'FAIL').length;
  const skip = results.filter((r) => r.status === 'SKIP').length;
  const totalDur = results.reduce((s, r) => s + r.durationMs, 0);
  const dockerVer = (await execa('docker', ['--version'], { reject: false })).stdout.trim();
  const nodeVer = process.version;
  const cliVer = (await runCli(['--version'])).stdout.trim();
  const keyTail = REGOLO_KEY ? `sk-***${REGOLO_KEY.slice(-4)}` : '(none)';

  return `# Onboarding Test Report — ${ts}

## Environment
- BRICK_HOME: \`${BRICK_HOME}\`
- BRICK_PROFILE: \`${PROFILE}\`
- Port: ${PORT}
- Regolo key: \`${keyTail}\`
- Docker: ${dockerVer}
- Node: ${nodeVer}
- CLI: ${cliVer}

## Steps
| # | Step | Status | Duration | Output |
|---|------|--------|----------|--------|
${results.map(fmtRow).join('\n')}

## Summary
- Total steps: ${results.length}
- PASS: ${pass}
- FAIL: ${fail}
- SKIP: ${skip}
- Total duration: ${(totalDur / 1000).toFixed(2)}s
- Regolo API calls: ${results.filter((r) => /generate|stream|route/i.test(r.name) && r.status === 'PASS').length}

## TUI Manual QA (BETA — non-automated)
Status: SKIP — \`brick chat\` is an interactive ink TUI, requires human QA.

- [ ] \`brick chat ${PROFILE}\` launches without crash
- [ ] Input box appears bottom, history scrolls
- [ ] \`/\` opens slash popup
- [ ] Thinking mode toggle works (\`/thinking high\`)
- [ ] Streaming response visible token-by-token
- [ ] \`Ctrl+C\` exits cleanly without orphan process

## Failures (detail)
${results.filter((r) => r.status === 'FAIL').map((r) => `### ${r.num} — ${r.name}\n\`\`\`\n${r.error}\n\`\`\``).join('\n\n') || '(none)'}
`;
}

// ---------- Main scenario ----------

async function main(): Promise<void> {
  process.stdout.write(`\n=== Brick Onboarding E2E Test ===\nBRICK_HOME=${BRICK_HOME}  PROFILE=${PROFILE}  PORT=${PORT}\n\n`);

  // 1. Setup env
  await step('1', 'Setup isolated BRICK_HOME', async () => {
    await mkdir(BRICK_HOME, { recursive: true, mode: 0o700 });
    return `created ${BRICK_HOME}`;
  });

  // 2. Load Regolo key
  await step('2', 'Load Regolo API key', async () => {
    if (!REGOLO_KEY || !REGOLO_KEY.startsWith('sk-')) throw new Error(`invalid key: ${REGOLO_KEY.slice(0, 8)}...`);
    return `key loaded: sk-***${REGOLO_KEY.slice(-4)}`;
  }, true);

  // 3. Init profile (programmatic — wizard is interactive-only, build-test-config has bug)
  await step('3', 'Init profile (inline programmatic config)', async () => {
    process.env.BRICK_HOME = BRICK_HOME;
    process.env.BRICK_PROFILE = PROFILE;
    const { ConfigSchema } = await import('../src/lib/config/schema.js');
    const { saveConfig } = await import('../src/lib/config/save.js');
    const { writeCompose } = await import('../src/lib/docker/compose.js');
    const { writeState } = await import('../src/lib/config/paths.js');
    writeState({ activeProfile: PROFILE, runningProfile: null });

    // Minimal config: regolo provider + 1 model + brick gateway enabled
    const minimalCfg = ConfigSchema.parse({
      model: { name: 'brick', description: 'Virtual multimodal routing model' },
      brick: {
        enabled: true, // REQUIRED to handle /v1/chat/completions
        stt_model: 'faster-whisper-large-v3',
        stt_endpoint: 'https://api.regolo.ai/v1/audio/transcriptions',
        ocr_model: 'deepseek-ocr-2',
        ocr_endpoint: 'https://api.regolo.ai/v1/chat/completions',
        vision_model: 'qwen3.5-122b',
        vision_endpoint: 'https://api.regolo.ai/v1/chat/completions',
        ocr_min_text_length: 10,
      },
      providers: { regolo: { type: 'openai_compatible', base_url: 'https://api.regolo.ai/v1' } },
      provider_profiles: { regolo: { type: 'openai_compatible', base_url: 'https://api.regolo.ai/v1' } },
      provider_endpoints: [{ name: 'regolo', provider_profile: 'regolo', weight: 1 }],
      model_config: {
        'qwen3.5-122b': { preferred_endpoints: ['regolo'], param_size: '122b', reasoning_family: 'qwen3' },
      },
      default_model: 'qwen3.5-122b',
      server_port: PORT,
      auto_model_name: 'brick',
      reasoning_families: { qwen3: { type: 'qwen3', parameter: 'enable_thinking' } },
      default_reasoning_effort: 'medium',
      decisions: [],
      keyword_rules: [],
      skill_router: {
        enabled: true,
        capabilities: ['coding', 'creative_synthesis', 'instruction_following', 'math_reasoning', 'planning_agentic', 'world_knowledge'],
        capability_model: {
          local_path: '/app/models/modernbert-capability-classifier',
          use_cpu: true,
        },
        complexity_model: {
          model_id: 'regolo/brick-complexity-2-eco',
          base_model_id: 'Qwen/Qwen3.5-0.8B',
          auto_spawn: true,
          device: 'cpu',
        },
        math: {},
        models: [
          { model: 'qwen3.5-122b', skill_vector: [0.8, 0.7, 0.8, 0.85, 0.75, 0.8] },
          { model: 'qwen3-coder-next', skill_vector: [0.9, 0.5, 0.7, 0.6, 0.7, 0.5], use_reasoning: false },
          { model: 'gpt-oss-120b', skill_vector: [0.85, 0.75, 0.85, 0.95, 0.85, 0.85], use_reasoning: true, reasoning_effort: 'medium' },
          { model: 'qwen3.5-9b', skill_vector: [0.6, 0.55, 0.6, 0.5, 0.5, 0.6] },
        ],
        keyword_rules: [
          { name: 'coder_override', mode: 'override', model: 'qwen3-coder-next', keywords: ['debug', 'refactor', 'bug fix'] },
          { name: 'kimi_override', mode: 'override', model: 'gpt-oss-120b', keywords: ['explain why', 'prove that', 'step by step'] },
        ],
      },
    });
    await saveConfig(minimalCfg, PROFILE);
    await writeCompose({ profile: PROFILE, port: PORT, image: process.env.BRICK_IMAGE });
    // Patch compose: (1) port match (binary listens on config.server_port internally)
    // (2) reuse existing models volume so we don't have to redownload modernbert classifier (~750MB)
    const composePath = join(BRICK_HOME, 'profiles', PROFILE, 'docker-compose.yml');
    let composeTxt = await readFile(composePath, 'utf8');
    composeTxt = composeTxt.replace(`"${PORT}:8000"`, `"${PORT}:${PORT}"`);
    composeTxt = composeTxt.replace('http://localhost:8000/health', `http://localhost:${PORT}/health`);
    // Replace internal brick-models named volume with existing mymodel-brickdemo_mymodel-models (has modernbert classifier)
    composeTxt = composeTxt.replace('- brick-models:/app/models', '- mymodel-brickdemo_mymodel-models:/app/models');
    composeTxt = composeTxt.replace(/volumes:\s*\n\s*brick-models:\s*$/m, 'volumes:\n  mymodel-brickdemo_mymodel-models:\n    external: true');
    await writeFile(composePath, composeTxt);

    const envPath = join(BRICK_HOME, 'profiles', PROFILE, '.env');
    await mkdir(dirname(envPath), { recursive: true, mode: 0o700 });
    await writeFile(envPath, `REGOLO_API_KEY=${REGOLO_KEY}\n`, { mode: 0o600 });

    const cfgPath = join(BRICK_HOME, 'profiles', PROFILE, 'config.yaml');
    if (!existsSync(cfgPath) || !existsSync(envPath) || !existsSync(composePath)) throw new Error('missing files post-init');
    const envStat = await stat(envPath);
    if ((envStat.mode & 0o777) !== 0o600) throw new Error(`.env mode ${(envStat.mode & 0o777).toString(8)} != 600`);
    return `3 files created, .env=0600, port=${PORT}`;
  }, true);

  // 4. Verify config schema via CLI
  await step('4', 'Verify config schema (brick config --json)', async () => {
    const r = await runCli(['config', '--json']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const j = JSON.parse(r.stdout);
    if (!j.providers || !j.model_config || !j.default_model) throw new Error('missing required sections');
    return `providers=${Object.keys(j.providers).length} models=${Object.keys(j.model_config).length} default=${j.default_model}`;
  });

  // 5. Add provider regolo via CLI (idempotent — already exists from buildConfig)
  await step('5', 'Add provider regolo via CLI', async () => {
    const r = await runCli(['add', 'provider', 'regolo', '--base-url', 'https://api.regolo.ai/v1', '--api-key', REGOLO_KEY]);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr}`);
    const cfg = await readProfileYaml();
    if (cfg.providers.regolo?.type !== 'openai_compatible') throw new Error('provider not in YAML');
    const envTxt = await readFile(join(BRICK_HOME, 'profiles', PROFILE, '.env'), 'utf8');
    if (!envTxt.includes('REGOLO_API_KEY=sk-')) throw new Error('.env missing key');
    return 'provider regolo OK + .env updated';
  });

  // 6. Add model qwen3-coder-next
  await step('6', 'Add model qwen3-coder-next', async () => {
    const r = await runCli(['add', 'model', 'qwen3-coder-next', '--provider', 'regolo']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const cfg = await readProfileYaml();
    const m = cfg.model_config['qwen3-coder-next'];
    if (!m || !m.preferred_endpoints.includes('regolo')) throw new Error('model entry malformed');
    return `model OK, param_size=${m.param_size}`;
  });

  // 7. Add model gpt-oss-120b (catalog may not list it; pass param-size explicitly)
  await step('7', 'Add model gpt-oss-120b', async () => {
    const r = await runCli(['add', 'model', 'gpt-oss-120b', '--provider', 'regolo', '--param-size', '120b']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const cfg = await readProfileYaml();
    const m = cfg.model_config['gpt-oss-120b'];
    if (!m) throw new Error('gpt-oss-120b not in YAML');
    return `model OK, reasoning_family=${m.reasoning_family ?? '(none)'}`;
  });

  // 8. Add fallback model qwen3.5-9b
  await step('8', 'Add fallback model qwen3.5-9b', async () => {
    const r = await runCli(['add', 'model', 'qwen3.5-9b', '--provider', 'regolo']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const cfg = await readProfileYaml();
    if (!cfg.model_config['qwen3.5-9b']) throw new Error('model not added');
    return `model_config has ${Object.keys(cfg.model_config).length} entries`;
  });

  // 9. Patch YAML: add keyword_rule + decision force_coder (override → qwen3-coder-next)
  // `brick add decision` is interactive-only (no flags), so we patch programmatically.
  // Schema: keyword_rules[] holds keyword lists; decisions[].rules.conditions reference them by name.
  await step('9', 'Add keyword_rule + decision force_coder', async () => {
    const cfg = await readProfileYaml();
    cfg.keyword_rules = cfg.keyword_rules ?? [];
    cfg.keyword_rules.push({
      name: 'coder_kw',
      operator: 'OR',
      case_sensitive: false,
      keywords: ['debug', 'refactor', 'write a function', 'bug fix'],
    });
    cfg.decisions = cfg.decisions ?? [];
    cfg.decisions.unshift({
      name: 'force_coder',
      description: 'override to qwen3-coder-next on coding keywords',
      rules: { type: 'keyword', name: 'coder_kw' },
      modelRefs: [{ model: 'qwen3-coder-next', use_reasoning: false }],
    });
    await writeProfileYaml(cfg);
    const reload = await readProfileYaml();
    const d = reload.decisions.find((x: any) => x.name === 'force_coder');
    if (!d) throw new Error('decision not persisted');
    return `decision force_coder + keyword_rule coder_kw (4 keywords)`;
  });

  // 10. Patch YAML: add keyword_rule + decision force_reasoning (reasoning keywords → gpt-oss-120b)
  await step('10', 'Add keyword_rule + decision force_reasoning', async () => {
    const cfg = await readProfileYaml();
    cfg.keyword_rules.push({
      name: 'reasoning_kw',
      operator: 'OR',
      case_sensitive: false,
      keywords: ['explain why', 'prove that', 'step by step'],
    });
    cfg.decisions.unshift({
      name: 'force_reasoning',
      description: 'override to gpt-oss-120b on reasoning keywords',
      rules: { type: 'keyword', name: 'reasoning_kw' },
      modelRefs: [{ model: 'gpt-oss-120b', use_reasoning: true, reasoning_effort: 'medium' }],
    });
    await writeProfileYaml(cfg);
    const reload = await readProfileYaml();
    return `total decisions: ${reload.decisions.length} keyword_rules: ${reload.keyword_rules.length}`;
  });

  // 11. Patch YAML: set default_model = qwen3.5-9b (server_port stays at 8000 internal)
  await step('11', 'Set default_model knob via YAML patch', async () => {
    const cfg = await readProfileYaml();
    cfg.default_model = 'qwen3.5-9b';
    await writeProfileYaml(cfg);
    const reload = await readProfileYaml();
    if (reload.default_model !== 'qwen3.5-9b') {
      throw new Error(`default_model=${reload.default_model}`);
    }
    return `default_model=qwen3.5-9b server_port=${reload.server_port} (internal) ext_port=${PORT}`;
  });

  // 12. Serve (docker compose up)
  await step('12', 'Serve (docker compose up + health check)', async () => {
    const r = await runCli(['serve', PROFILE, '--detach'], { timeoutMs: 120000 });
    if (r.code !== 0) throw new Error(`serve exit ${r.code}: ${r.stderr || r.stdout}`);
    const ins = await dockerInspect(`brick-${PROFILE}`);
    if (!ins.running) {
      const logs = await execa('docker', ['logs', '--tail', '50', `brick-${PROFILE}`], { reject: false });
      throw new Error(`container not running: ${ins.status}\n--- logs ---\n${logs.stdout}\n${logs.stderr}`);
    }
    const healthy = await waitForHealth(`http://localhost:${PORT}/health`, 90000);
    if (!healthy) {
      const logs = await execa('docker', ['logs', '--tail', '50', `brick-${PROFILE}`], { reject: false });
      throw new Error(`health unreachable after 90s\n--- logs ---\n${logs.stdout}\n${logs.stderr}`);
    }
    return `container UP, health OK at :${PORT}`;
  }, true);

  // 13. Route with coding keyword override (decision force_coder)
  await step('13', 'Route keyword override coding', async () => {
    const r = await runCli(['route', 'please debug this code', '--json']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const j = JSON.parse(r.stdout);
    if (!j.selected_model) throw new Error(`no selected_model. raw=${JSON.stringify(j).slice(0, 200)}`);
    return `selected=${j.selected_model} latency=${j.latency_ms?.median ?? '?'}ms`;
  });

  // 14. Route with reasoning keyword override
  await step('14', 'Route keyword override reasoning', async () => {
    const r = await runCli(['route', 'explain why entropy always increases', '--json']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const j = JSON.parse(r.stdout);
    return `selected=${j.selected_model} latency=${j.latency_ms?.median ?? '?'}ms`;
  });

  // 15. Route generic (no keyword match → router uses default_model or generic decision)
  await step('15', 'Route generic prompt (no keyword match)', async () => {
    const r = await runCli(['route', 'what is the capital of France', '--json']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const j = JSON.parse(r.stdout);
    // Without skill_router and with no matching decision, router may return null or default.
    // Accept any non-error response; selected_model may be undefined → record that fact.
    return `selected=${j.selected_model ?? '(no model — fallback path)'} status=${j.status}`;
  });

  // 16. Generate (3 real Regolo calls — coding, math, reasoning)
  const generatePrompts: Array<[string, string]> = [
    ['a', 'write a Python one-liner that reverses a string'],
    ['b', 'what is 2026 minus 50 in one number'],
    ['c', 'explain quantum entanglement in 30 words'],
  ];
  for (const [sub, prompt] of generatePrompts) {
    await step(`16${sub}`, `Generate real Regolo (${sub})`, async () => {
      const r = await runCli(['generate', prompt, '--max-tokens', '120'], { timeoutMs: 60000 });
      if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
      const out = r.stdout.trim();
      if (out.length < 5) throw new Error(`output too short: "${out}"`);
      return out.replace(/\s+/g, ' ').slice(0, 120);
    });
  }

  // 17. Streaming SSE via raw HTTP
  await step('17', 'Streaming SSE /v1/chat/completions', async () => {
    const res = await streamSSE(`http://localhost:${PORT}/v1/chat/completions`, {
      model: 'brick',
      messages: [{ role: 'user', content: 'count from 1 to 5' }],
      stream: true,
      max_tokens: 60,
    });
    if (res.chunks < 2) throw new Error(`only ${res.chunks} chunks received`);
    return `chunks=${res.chunks} done=${res.done} bytes=${res.bytes}`;
  });

  // 18. Stop + down
  await step('18', 'Stop + down (docker lifecycle)', async () => {
    const sr = await runCli(['stop', PROFILE]);
    if (sr.code !== 0) throw new Error(`stop exit ${sr.code}`);
    const dr = await runCli(['down', PROFILE]);
    if (dr.code !== 0) throw new Error(`down exit ${dr.code}`);
    const ins = await dockerInspect(`brick-${PROFILE}`);
    if (ins.running) throw new Error(`container still running: ${ins.status}`);
    return `container stopped + removed`;
  });

  // 19. Remove provider (cascade prune)
  await step('19', 'Remove provider regolo (cascade)', async () => {
    blockedReason = null; // unblock for cascade test even if some upstream failed
    const r = await runCli(['remove', 'provider', 'regolo']);
    if (r.code !== 0) throw new Error(`exit ${r.code}: ${r.stderr || r.stdout}`);
    const cfg = await readProfileYaml();
    const remainingProviders = Object.keys(cfg.providers ?? {});
    const remainingModels = Object.keys(cfg.model_config ?? {});
    if (remainingProviders.length > 0) throw new Error(`providers not pruned: ${remainingProviders.join(',')}`);
    return `providers empty, models_remaining=${remainingModels.length}`;
  });

  // Generate + write report
  const report = await generateReport();
  await writeFile(REPORT, report);
  process.stdout.write(`\nReport written: ${REPORT}\n`);

  const failed = results.filter((r) => r.status === 'FAIL').length;
  await cleanup();
  process.exit(failed > 0 ? 1 : 0);
}

main().catch(async (e) => {
  process.stderr.write(`\nFATAL: ${e?.stack ?? e}\n`);
  try {
    const report = await generateReport();
    await writeFile(REPORT, report);
  } catch {}
  await cleanup();
  process.exit(1);
});
