// Interop check of the Go /api/debug and /api/hmi namespaces with the Node socket.io-client.
// SOCKET_IO_CLIENT is the folder of the socket.io-client package: see run.sh.
const { io } = require(process.env.SOCKET_IO_CLIENT);
const clientVersion = require(`${process.env.SOCKET_IO_CLIENT}/package.json`).version;

const URL_BASE = process.env.INTEROP_URL || 'http://127.0.0.1:13101';
const CONTROL = process.env.INTEROP_CONTROL_URL || 'http://127.0.0.1:13102';
const PING_MS = Number(process.env.INTEROP_PING_MS || 1500);

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
let failures = 0;

function check(name, condition, detail) {
  if (condition) {
    console.log(`  ok    ${name}`);
  } else {
    failures += 1;
    console.log(`  FAIL  ${name}${detail === undefined ? '' : `: ${detail}`}`);
  }
}

async function control(method, route) {
  const res = await fetch(`${CONTROL}${route}`, { method });
  return res.json();
}

function once(socket, event, timeoutMs = 5000) {
  return new Promise((resolve) => {
    const timer = setTimeout(() => resolve({ timeout: true }), timeoutMs);
    socket.once(event, (...args) => {
      clearTimeout(timer);
      resolve({ args });
    });
  });
}

function connected(socket) {
  return new Promise((resolve) => {
    const timer = setTimeout(() => resolve({ ok: false, error: 'timeout' }), 5000);
    socket.once('connect', () => {
      clearTimeout(timer);
      resolve({ ok: true });
    });
    socket.once('connect_error', (error) => {
      clearTimeout(timer);
      resolve({ ok: false, error });
    });
  });
}

async function debugScenario(label, transports) {
  console.log(`\n[socket.io-client ${clientVersion}] /api/debug, ${label}`);
  let { tokens } = await control('GET', '/tokens');
  const options = { reconnection: false, forceNew: true, auth: { token: tokens.admin } };
  if (transports) options.transports = transports;
  const socket = io(`${URL_BASE}/api/debug`, options);
  const greeting = once(socket, 'connected');
  const result = await connected(socket);
  check('connects with auth.token', result.ok, result.error && result.error.message);
  const hello = await greeting;
  check('receives connected {status: ok}', !hello.timeout && hello.args[0].status === 'ok', JSON.stringify(hello));
  check(`transport is ${transports ? transports[0] : 'polling'}`, socket.io.engine.transport.name === (transports ? transports[0] : 'polling'), socket.io.engine.transport.name);

  let reply = once(socket, 'debug_response');
  socket.emit('debug_command', { command: '41 00 00' });
  let response = await reply;
  check('debug_command is answered', !response.timeout && response.args[0].success === true && response.args[0].data === '7E 41 00 00', JSON.stringify(response));

  const acked = await socket.timeout(3000).emitWithAck('debug_command', { command: '44 00 01' }).then((args) => args, (err) => ({ err: err.message }));
  check('an event with an ack is acknowledged', acked === undefined || Array.isArray(acked) || !acked.err, JSON.stringify(acked));

  reply = once(socket, 'reauth_result');
  socket.emit('reauth', { token: tokens.admin });
  response = await reply;
  check('reauth succeeds', !response.timeout && response.args[0].success === true, JSON.stringify(response));

  reply = once(socket, 'reauth_result');
  socket.emit('reauth', { token: tokens.viewer });
  response = await reply;
  check('reauth with an HMI role is Forbidden', !response.timeout && response.args[0].error === 'Forbidden', JSON.stringify(response));

  await sleep(PING_MS * 2 + 300);
  check('stays connected across ping cycles', socket.connected);

  await control('POST', '/logout?role=admin');
  reply = once(socket, 'debug_response');
  socket.emit('debug_command', { command: '41 00 00' });
  response = await reply;
  check('a signed-out token is refused', !response.timeout && response.args[0].error === 'Unauthorized', JSON.stringify(response));
  socket.disconnect();

  ({ tokens } = await control('GET', '/tokens'));
  const viewer = io(`${URL_BASE}/api/debug`, { ...options, auth: { token: tokens.viewer } });
  const refused = await connected(viewer);
  check('a viewer is refused at connect', !refused.ok && refused.error.message === 'Connection rejected by server', refused.error && refused.error.message);
  viewer.close();

  const anonymous = io(`${URL_BASE}/api/debug`, { ...options, auth: {}, query: { token: tokens.engineer } });
  const viaQuery = await connected(anonymous);
  check('the token query parameter is accepted', viaQuery.ok, viaQuery.error && viaQuery.error.message);
  anonymous.close();
}

async function hmiScenario(label, transports) {
  console.log(`\n[socket.io-client ${clientVersion}] /api/hmi, ${label}`);
  const { tokens, build } = await control('GET', '/tokens');
  const options = { reconnection: false, forceNew: true, auth: (callback) => callback({ token: tokens.operator }) };
  if (transports) options.transports = transports;
  const socket = io(`${URL_BASE}/api/hmi`, options);
  const result = await connected(socket);
  check('connects with an auth callback', result.ok, result.error && result.error.message);
  check(`transport is ${transports ? transports[0] : 'polling'} (no upgrade offered)`, socket.io.engine.transport.name === (transports ? transports[0] : 'polling'));

  const live = new Promise((resolve) => {
    const timer = setTimeout(() => resolve(null), 5000);
    socket.on('hmi_status', (status) => {
      if (status.state === 'live') {
        clearTimeout(timer);
        resolve(status);
      }
    });
  });
  socket.emit('in', { t: 'o', n: 0 });
  const status = await live;
  check('hmi_status live with role and build', status && status.role === 2 && status.build === build, JSON.stringify(status));

  const before = (await control('GET', '/state')).hostWrites;
  const values = new Promise((resolve) => {
    const timer = setTimeout(() => resolve(null), 5000);
    socket.once('hmi_values', (bytes, ack) => {
      clearTimeout(timer);
      resolve({ bytes, ack });
    });
  });
  socket.emit('in', { t: 'w', h: build, g: 7, v: new Uint8Array([0x2a, 0x00]), n: 1 });
  const got = await values;
  const view = got && new Uint8Array(got.bytes);
  check('a binary write reaches the host and its value comes back as binary', view && view.length === 14 && view[8] === 7 && view[12] === 0x2a, view && Buffer.from(view).toString('hex'));
  check('hmi_values asks for an acknowledgement', got && typeof got.ack === 'function');
  if (got && got.ack) got.ack();
  check('the host counted one write', (await control('GET', '/state')).hostWrites === before + 1);

  const second = new Promise((resolve) => {
    const timer = setTimeout(() => resolve(null), 5000);
    socket.once('hmi_values', (bytes, ack) => {
      clearTimeout(timer);
      if (ack) ack();
      resolve(new Uint8Array(bytes));
    });
  });
  socket.emit('in', { t: 'w', h: build, g: 8, v: new Uint8Array([1]), n: 2 });
  const next = await second;
  check('values flow again after the acknowledgement', next && next[8] === 8, next && Buffer.from(next).toString('hex'));

  const refusedSocket = io(`${URL_BASE}/api/hmi`, { ...options, auth: { token: 'garbage' } });
  const refused = await connected(refusedSocket);
  check('a bad token is refused with "unauthorized"', !refused.ok && refused.error.message === 'unauthorized', refused.error && refused.error.message);
  refusedSocket.close();
  socket.disconnect();
}

async function multiplexed() {
  console.log(`\n[socket.io-client ${clientVersion}] both namespaces on one connection`);
  const { tokens } = await control('GET', '/tokens');
  const manager = new (require(process.env.SOCKET_IO_CLIENT).Manager)(URL_BASE, { reconnection: false, transports: ['websocket'] });
  const dbg = manager.socket('/api/debug', { auth: { token: tokens.engineer } });
  const view = manager.socket('/api/hmi', { auth: { token: tokens.viewer } });
  const [a, b] = await Promise.all([connected(dbg), connected(view)]);
  check('both namespaces join', a.ok && b.ok, JSON.stringify([a, b]));
  check('one Engine.IO session serves them', (await control('GET', '/state')).sessions === 1);
  const reply = once(dbg, 'debug_response');
  dbg.emit('debug_command', { command: '45 DE AD 00 00' });
  const response = await reply;
  check('debug works beside hmi', !response.timeout && response.args[0].data === '7E 45 DE AD 00 00', JSON.stringify(response));
  const left = once(view, 'disconnect', 1000);
  dbg.disconnect();
  await sleep(200);
  check('leaving one namespace keeps the other', view.connected && (await left).timeout);
  view.disconnect();
}

(async () => {
  const before = await control('GET', '/state');
  await debugScenario('websocket (the editor)', ['websocket']);
  await debugScenario('polling', ['polling']);
  await hmiScenario('default transports (the HMI page)', undefined);
  await hmiScenario('websocket', ['websocket']);
  await multiplexed();
  await sleep(1000);
  const after = await control('GET', '/state');
  check('no Engine.IO session is left', after.sessions === 0, String(after.sessions));
  check('goroutines return to the baseline', after.goroutines <= before.goroutines + 2, `${before.goroutines} -> ${after.goroutines}`);
  console.log(`\nnode interop: ${failures === 0 ? 'PASS' : `FAIL (${failures})`}`);
  process.exit(failures === 0 ? 0 : 1);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
