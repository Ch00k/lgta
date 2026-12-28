// Tests of proxy.mjs, which lies beside this file. They run in a container without a network, in which the hosts *.test
// are loopback addresses, see TestProxyProgram.

import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import net from "node:net";
import { after, before, test } from "node:test";
import { createInterface } from "node:readline";
import tls from "node:tls";

const program = readFileSync(new URL("proxy.mjs", import.meta.url), "utf8");
const settle = (ms = 200) => new Promise((resolve) => setTimeout(resolve, ms));

let sockets = 0;

// startProxy runs the proxy as lgta does, and collects the hosts that it reports.
async function startProxy(t, limits = {}) {
	const socket = `/tmp/proxy-${sockets++}`;
	const settings = { socket, hosts: ["tls.test", "raw.test", "dead.test"], ...limits };
	const child = spawn(process.execPath, ["--input-type=module", "--eval", program, JSON.stringify(settings)], {
		stdio: ["pipe", "pipe", "inherit"],
	});
	t.after(() => child.kill());

	const refused = [];
	const lines = createInterface({ input: child.stdout });
	const [first] = await once(lines, "line");
	assert.deepEqual(JSON.parse(first), { ready: true });
	lines.on("line", (line) => {
		const message = JSON.parse(line);
		refused.push(message.more ? "more" : message.refused);
	});

	return { child, refused, connect: () => net.connect(socket) };
}

// ask sends the head of a request and returns the connection with the status of the answer.
async function ask(proxy, line) {
	const connection = proxy.connect();
	connection.on("error", () => {});
	connection.write(`${line}\r\nUser-Agent: test\r\n\r\n`);

	const [answer] = await once(connection, "data");

	return { connection, status: Number(answer.toString().split(" ")[1]) };
}

async function tunnel(proxy, host) {
	const { connection, status } = await ask(proxy, `CONNECT ${host}:443 HTTP/1.1`);
	assert.equal(status, 200);

	return connection;
}

const u16 = (number) => Buffer.from([number >> 8, number & 255]);
const vector = (size, content) => {
	const length = Buffer.alloc(size);
	length.writeUIntBE(content.length, 0, size);

	return Buffer.concat([length, content]);
};
const extension = (type, content) => Buffer.concat([u16(type), vector(2, content)]);
const named = (...names) =>
	extension(0, vector(2, Buffer.concat(names.map((n) => Buffer.concat([Buffer.from([0]), vector(2, Buffer.from(n))])))));
const record = (type, content) => Buffer.concat([Buffer.from([type, 3, 1]), vector(2, content)]);

// message is the hello of a TLS client with these extensions.
const message = (...extensions) =>
	Buffer.concat([
		Buffer.from([1]),
		vector(3, Buffer.concat([
			Buffer.from([3, 3]), randomBytes(32), vector(1, randomBytes(32)), vector(2, Buffer.from([0x13, 1])),
			vector(1, Buffer.from([0])), vector(2, Buffer.concat([extension(43, Buffer.from([2, 3, 4])), ...extensions])),
		])),
	]);
const hello = (...extensions) => record(22, message(...extensions));

const retry = record(22, Buffer.concat([
	Buffer.from([2]),
	vector(3, Buffer.concat([
		Buffer.from([3, 3]), createHash("sha256").update("HelloRetryRequest").digest(), Buffer.from([0, 0x13, 1, 0, 0, 0]),
	])),
]));

// tls.test speaks TLS and sends back what it gets. It has only one curve, for which a client has to send a second hello
// when it first tries another.
let secure;
// raw.test records what it gets, and answers each connection with the next of its answers.
let raw;
let received = [];
let answers = [];

before(async () => {
	execFileSync("openssl", ["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days",
		"2", "-subj", "/CN=tls.test", "-addext", "subjectAltName=DNS:tls.test", "-keyout", "/tmp/key", "-out", "/tmp/cert"],
	{ stdio: "ignore" });

	secure = tls.createServer({ key: readFileSync("/tmp/key"), cert: readFileSync("/tmp/cert"), ecdhCurve: "P-384" });
	secure.on("secureConnection", (socket) => socket.on("error", () => {}).pipe(socket));
	secure.on("tlsClientError", () => {});
	secure.listen(443, "127.0.0.1");

	raw = net.createServer((socket) => {
		const index = received.push(Buffer.alloc(0)) - 1;

		socket.on("error", () => {});
		socket.on("data", (data) => {
			if (received[index].length === 0 && answers.length > 0) {
				socket.write(answers.shift());
			}

			received[index] = Buffer.concat([received[index], data]);
		});
	});
	raw.listen(443, "127.0.0.2");

	await Promise.all([once(secure, "listening"), once(raw, "listening")]);
});

after(() => {
	secure.close();
	raw.close();
});

for (const [name, options] of Object.entries({
	"TLS 1.3": { ecdhCurve: "P-384" },
	"TLS 1.3 with a second hello": { ecdhCurve: "X25519:P-384" },
	"TLS 1.2": { maxVersion: "TLSv1.2" },
	"a session that is resumed": { resumed: true },
})) {
	test(`carries ${name}`, async (t) => {
		const proxy = await startProxy(t);
		let session;

		for (let round = 0; round < (options.resumed ? 2 : 1); round++) {
			const socket = tls.connect({
				...options, session, socket: await tunnel(proxy, "tls.test"), servername: "tls.test",
				ca: readFileSync("/tmp/cert"),
			});
			socket.on("session", (value) => (session = value));
			await once(socket, "secureConnect");
			assert.equal(socket.isSessionReused(), round > 0);

			const sent = randomBytes(3_000_000);
			const back = [];
			let size = 0;

			socket.write(sent);

			for await (const chunk of socket) {
				back.push(chunk);
				size += chunk.length;

				if (size === sent.length) {
					break;
				}
			}

			assert.ok(Buffer.concat(back).equals(sent));
		}

		assert.deepEqual(proxy.refused, []);
	});
}

test("refuses other requests", async (t) => {
	const proxy = await startProxy(t);
	const requests = {
		"CONNECT evil.test:443 HTTP/1.1": "evil.test:443",
		"CONNECT tls.test:80 HTTP/1.1": "tls.test:80",
		"CONNECT tls.test.:443 HTTP/1.1": "tls.test.:443",
		"CONNECT tls.test.evil.test:443 HTTP/1.1": "tls.test.evil.test:443",
		"CONNECT 127.0.0.1:443 HTTP/1.1": "127.0.0.1:443",
		"CONNECT [::1]:443 HTTP/1.1": "[::1]:443",
		"CONNECT tls.test HTTP/1.1": "tls.test",
		"GET http://tls.test/ HTTP/1.1": "http://tls.test/",
		"GET tls.test:443 HTTP/1.1": "tls.test:443",
		"nonsense": "an unknown host",
	};

	for (const line of Object.keys(requests)) {
		assert.equal((await ask(proxy, line)).status, 403, line);
	}

	await ask(proxy, "CONNECT evil.test:443 HTTP/1.1");
	await settle();
	assert.deepEqual(proxy.refused, [...new Set(Object.values(requests))]);
});

test("answers when a server cannot be reached", async (t) => {
	const proxy = await startProxy(t);

	assert.equal((await ask(proxy, "CONNECT dead.test:443 HTTP/1.1")).status, 502);
	assert.deepEqual(proxy.refused, []);
});

const hiddenName = "a hidden server behind raw.test";
const cut = message(named("raw.test"));

for (const [name, sent, reported] of [
	["another name", hello(named("evil.test")), "evil.test behind raw.test"],
	["no name", hello(), hiddenName],
	["an encrypted name", hello(named("raw.test"), extension(0xfe0d, Buffer.from([0]))), hiddenName],
	["an encrypted name first", hello(extension(0xfe0d, Buffer.from([0])), named("raw.test")), hiddenName],
	["the older encrypted name", hello(named("raw.test"), extension(0xffce, Buffer.from([0]))), hiddenName],
	["no TLS", Buffer.from("GET / HTTP/1.1\r\nHost: evil.test\r\n\r\n"), "raw.test without TLS"],
	["an empty record", record(22, Buffer.alloc(0)), "raw.test without TLS"],
	["two names", hello(named("raw.test", "evil.test"))],
	["two lists of names", hello(named("raw.test"), named("evil.test"))],
	["another message", record(22, Buffer.concat([Buffer.from([2]), message(named("raw.test")).subarray(1)]))],
	["more after the hello", record(22, Buffer.concat([message(named("raw.test")), Buffer.from([1])]))],
	["a field that is too long", record(22, Buffer.concat([cut.subarray(0, 38), Buffer.from([255]), cut.subarray(39)]))],
	["an endless hello", Buffer.concat([record(22, Buffer.from([1, 255, 255, 255])), record(22, Buffer.alloc(9000))])],
]) {
	test(`refuses a hello with ${name}`, async (t) => {
		const proxy = await startProxy(t);

		received = [];

		const connection = await tunnel(proxy, "raw.test");

		connection.write(sent);
		await once(connection.resume(), "close");
		assert.equal(Buffer.concat(received).length, 0, "the server got something");
		await settle();
		assert.deepEqual(proxy.refused, reported === undefined ? [] : [reported]);
	});
}

test("passes on a hello in pieces as it is", async (t) => {
	const proxy = await startProxy(t);
	const whole = message(named("Raw.Test"));
	const sent = Buffer.concat([record(22, whole.subarray(0, 2)), record(22, whole.subarray(2, 50)), record(22, whole.subarray(50))]);

	received = [];

	const connection = await tunnel(proxy, "RAW.test");

	for (const byte of sent) {
		connection.write(Buffer.from([byte]));
		await new Promise(setImmediate);
	}

	await settle();
	assert.ok(received[0].equals(sent));
	connection.destroy();
});

for (const between of [Buffer.alloc(0), record(20, Buffer.from([1]))]) {
	test(`checks a second hello after ${between.length} bytes`, async (t) => {
		const proxy = await startProxy(t);
		const first = hello(named("raw.test"));

		received = [];
		answers = [retry];

		const connection = await tunnel(proxy, "raw.test");

		connection.write(Buffer.concat([first, between, hello(named("evil.test"))]));
		await once(connection.resume(), "close");
		assert.ok(received[0].equals(Buffer.concat([first, between])));
		await settle();
		assert.deepEqual(proxy.refused, ["evil.test behind raw.test"]);
	});
}

test("copes with a hello in as many records as possible", { timeout: 5000 }, async (t) => {
	const proxy = await startProxy(t);
	const long = message(named("raw.test"), extension(21, Buffer.alloc(16_000)));
	const sent = Buffer.concat([...long].map((byte) => record(22, Buffer.from([byte]))));

	received = [];

	const connections = await Promise.all(Array.from({ length: 20 }, () => tunnel(proxy, "raw.test")));
	connections.forEach((connection) => connection.write(sent));

	while (Buffer.concat(received).length < connections.length * sent.length) {
		await settle(50);
	}

	connections.forEach((connection) => connection.destroy());
});

test("limits the head of a request", async (t) => {
	const connection = (await startProxy(t)).connect();

	connection.on("error", () => {});
	connection.write("CONNECT tls.test:443 HTTP/1.1\r\nX: " + "x".repeat(100_000));
	await once(connection.resume(), "close");
});

test("limits the time to start", { timeout: 5000 }, async (t) => {
	const proxy = await startProxy(t, { startTimeout: 300 });
	const silent = proxy.connect().resume();
	const withoutHello = (await tunnel(proxy, "raw.test")).resume();
	const withoutAnswer = (await tunnel(proxy, "raw.test")).resume();

	withoutAnswer.write(hello(named("raw.test")));
	await Promise.all([silent, withoutHello, withoutAnswer].map((connection) => once(connection, "close")));
});

test("limits idle connections", { timeout: 5000 }, async (t) => {
	const proxy = await startProxy(t, { idleTimeout: 600 });
	const socket = tls.connect({ socket: await tunnel(proxy, "tls.test"), servername: "tls.test", rejectUnauthorized: false });

	await once(socket, "secureConnect");
	socket.on("error", () => {}).resume();

	for (let i = 0; i < 5; i++) {
		await settle();
		assert.ok(!socket.destroyed, "a connection in use was closed");
		socket.write("x");
	}

	await once(socket, "close");
});

test("limits the number of connections", { timeout: 5000 }, async (t) => {
	const proxy = await startProxy(t, { maxConnections: 2 });
	const first = await tunnel(proxy, "raw.test");
	await tunnel(proxy, "raw.test");

	const third = proxy.connect().on("error", () => {}).resume();
	await once(third, "close");

	first.destroy();
	await settle();
	await tunnel(proxy, "raw.test");
});

test("limits what it reports", async (t) => {
	const proxy = await startProxy(t);

	for (let i = 0; i < 30; i++) {
		await ask(proxy, `CONNECT ${i}\x01${"x".repeat(1000)}\x9b:443 HTTP/1.1`);
	}

	await settle();
	assert.equal(proxy.refused.length, 11);
	assert.equal(proxy.refused[10], "more");
	assert.equal(proxy.refused[0], `0${"x".repeat(1000)}:443`); // so that a credential in it is recognised
});

test("ends with its input, also while it is in use", { timeout: 5000 }, async (t) => {
	const proxy = await startProxy(t);

	await tunnel(proxy, "raw.test");
	proxy.child.stdin.end();
	assert.deepEqual(await once(proxy.child, "exit"), [0, null]);
});
