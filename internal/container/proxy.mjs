// The proxy between an agent and its model's servers. It runs in a container of its own, listens on a unix socket and
// makes connections to the hosts that it is given, on port 443. The agent can be misled, so everything that arrives here
// is hostile. It prints one JSON object per line: {"ready": true}, then {"refused": "<host>"} for each host that it
// refuses, and {"more": true} when those are too many. It stops when its stdin closes, which also happens when lgta is killed.

import { createHash } from "node:crypto";
import { once } from "node:events";
import net from "node:net";

const settings = {
	maxConnections: 64,
	startTimeout: 20_000, // until both ends have said hello
	idleTimeout: 600_000, // a model can think for minutes without sending anything
	...JSON.parse(process.argv[1]), // socket and hosts
};

const PORT = "443";
const MAX_HEAD = 8 << 10;
const MAX_HELLO = 16 << 10; // of a TLS client, usually below 2 KB

// An agent can make up hosts without end.
const MAX_REPORTS = 10;

const RECORD_CIPHER_CHANGE = 20;
const RECORD_HANDSHAKE = 22;
const CLIENT_HELLO = 1;
const SERVER_HELLO = 2;
const EXTENSION_SERVER_NAME = 0;
// Both hide the real server name from everyone but the server. A CDN would obey it.
const EXTENSIONS_HIDDEN_NAME = [0xfe0d, 0xffce];

// The random number that makes a server's hello a request for another hello of the client (RFC 8446, 4.1.3).
const RETRY_RANDOM = createHash("sha256").update("HelloRetryRequest").digest();

const print = (message) => process.stdout.write(JSON.stringify(message) + "\n");

const reported = new Set();

function report(host) {
	// Without these characters lgta recognises a credential in it.
	host = host.replace(/[^\x20-\x7e]/g, "");

	if (reported.has(host) || reported.size > MAX_REPORTS) {
		return;
	}

	reported.add(host);
	print(reported.size > MAX_REPORTS ? { more: true } : { refused: host });
}

// Refusal is an error that names the host to report.
class Refusal extends Error {
	constructor(host) {
		super("refused");
		this.host = host;
	}
}

// Reader reads a socket in pieces of a chosen size. What it has read ahead is in rest.
class Reader {
	rest = Buffer.alloc(0);

	constructor(socket, signal) {
		this.socket = socket;
		this.signal = signal;
	}

	// more waits for further data.
	async more() {
		let chunk;

		while ((chunk = this.socket.read()) === null) {
			if (this.socket.readableEnded) {
				throw new Error("the connection ended");
			}

			await once(this.socket, "readable", { signal: this.signal });
		}

		this.rest = Buffer.concat([this.rest, chunk]);
	}

	async peek(size) {
		while (this.rest.length < size) {
			await this.more();
		}

		return this.rest.subarray(0, size);
	}

	async take(size) {
		const taken = await this.peek(size);
		this.rest = this.rest.subarray(size);

		return taken;
	}

	// takeHead returns the head of an HTTP request, with the empty line at its end.
	async takeHead() {
		let end;

		while ((end = this.rest.indexOf("\r\n\r\n")) < 0) {
			if (this.rest.length > MAX_HEAD) {
				throw new Error("the head of the request is too long");
			}

			await this.more();
		}

		return (await this.take(end + 4)).toString("latin1");
	}

	// takeRecord returns a TLS record of this type, or nothing when the next one has another type.
	async takeRecord(type) {
		const header = await this.peek(5);

		return header[0] === type ? this.take(5 + header.readUInt16BE(3)) : undefined;
	}
}

// Fields reads the fields of a TLS message. Anything that does not add up is an error.
class Fields {
	constructor(data) {
		this.data = data;
	}

	take(size) {
		if (size > this.data.length) {
			throw new Error("a field is cut off");
		}

		const taken = this.data.subarray(0, size);
		this.data = this.data.subarray(size);

		return taken;
	}

	number(size) {
		return this.take(size).readUIntBE(0, size);
	}

	// vector returns the content of a field that begins with its length.
	vector(lengthSize) {
		return this.take(this.number(lengthSize));
	}

	get empty() {
		return this.data.length === 0;
	}

	end() {
		if (!this.empty) {
			throw new Error("something follows the last field");
		}
	}
}

// takeHello returns the hello of a TLS client as it was sent. It refuses one that is for another server than host, or
// that does not say so in the open.
async function takeHello(reader, host) {
	const records = [];
	let message = Buffer.alloc(0);
	let missing = 4; // the header of the message, until its length is known

	while (missing > 0) {
		const record = await reader.takeRecord(RECORD_HANDSHAKE);
		if (record === undefined || record.length === 5) {
			throw new Refusal(`${host} without TLS`);
		}

		records.push(record);
		message = Buffer.concat([message, record.subarray(5)]);
		missing = message.length < 4 ? 4 - message.length : 4 + message.readUIntBE(1, 3) - message.length;

		if (message.length + missing > MAX_HELLO) {
			throw new Error("the hello of the client is too long");
		}
	}

	const name = serverName(new Fields(message));
	if (name === undefined) {
		throw new Refusal(`a hidden server behind ${host}`);
	}

	if (name.toLowerCase() !== host) {
		throw new Refusal(`${name} behind ${host}`);
	}

	return Buffer.concat(records);
}

// serverName returns the name in a TLS client's hello, or nothing when it has none or can have another one hidden.
function serverName(message) {
	if (message.number(1) !== CLIENT_HELLO) {
		throw new Error("not the hello of a client");
	}

	const hello = new Fields(message.vector(3));
	message.end();

	hello.take(2 + 32); // the version and a random number
	hello.vector(1); // the session
	hello.vector(2); // the ciphers
	hello.vector(1); // the compression methods

	const extensions = new Fields(hello.vector(2));
	hello.end();

	let name;

	while (!extensions.empty) {
		const type = extensions.number(2);
		const content = new Fields(extensions.vector(2));

		if (EXTENSIONS_HIDDEN_NAME.includes(type)) {
			return undefined;
		}

		if (type !== EXTENSION_SERVER_NAME) {
			continue;
		}

		const names = new Fields(content.vector(2));
		content.end();

		// Servers differ in which of two names they obey.
		if (name !== undefined || names.number(1) !== 0) {
			throw new Error("more than one server name, or one of an unknown kind");
		}

		name = names.vector(2).toString("latin1");
		names.end();
	}

	return name;
}

// asksForRetry reads the beginning of what a server answers to a hello. A client that is asked for another hello could
// use it to name another server.
async function asksForRetry(reader) {
	const [type, , , high, low] = await reader.peek(5);
	const size = Math.min(high * 256 + low, 38);
	const start = (await reader.peek(5 + size)).subarray(5);

	return type === RECORD_HANDSHAKE && start[0] === SERVER_HELLO && start.subarray(6, 38).equals(RETRY_RANDOM);
}

// target returns the host that a request asks for, or refuses it.
function target(head) {
	const [method, address] = head.slice(0, head.indexOf("\r\n")).split(" ");
	const [, host, port] = /^(.*):(\d+)$/.exec(address) ?? [];

	if (method !== "CONNECT" || port !== PORT || !settings.hosts.includes(host.toLowerCase())) {
		throw new Refusal(address ?? "an unknown host");
	}

	return host.toLowerCase();
}

async function serve(client, sockets, signal) {
	const agent = new Reader(client, signal);
	const host = target(await agent.takeHead());

	// Node's own limit per address, a quarter of a second, is too short for a distant server.
	const upstream = net.connect({ host, port: Number(PORT), autoSelectFamilyAttemptTimeout: 2000 });
	sockets.push(upstream);
	upstream.on("error", () => {}); // "close" follows
	client.on("close", () => upstream.destroy());

	await once(upstream, "connect", { signal });
	upstream.on("close", () => client.destroySoon());
	client.write("HTTP/1.1 200 Connection Established\r\n\r\n");
	upstream.write(await takeHello(agent, host));

	const server = new Reader(upstream, signal);

	if (await asksForRetry(server)) {
		client.write(server.rest);
		server.rest = Buffer.alloc(0);

		const change = await agent.takeRecord(RECORD_CIPHER_CHANGE);
		if (change !== undefined) {
			upstream.write(change);
		}

		upstream.write(await takeHello(agent, host));
	}

	client.write(server.rest);
	upstream.write(agent.rest);
	client.pipe(upstream);
	upstream.pipe(client);
}

const server = net.createServer(async (client) => {
	const starting = new AbortController();
	const giveUp = () => starting.abort();
	const timer = setTimeout(giveUp, settings.startTimeout);
	const sockets = [client];

	client.on("error", giveUp);
	client.on("close", giveUp);
	client.setTimeout(settings.idleTimeout, () => client.destroy());

	try {
		await serve(client, sockets, starting.signal);
	} catch (error) {
		if (error instanceof Refusal) {
			report(error.host);
		}

		// After the tunnel is open, this only looks like a broken TLS connection to the client.
		if (!client.destroyed) {
			const status = error instanceof Refusal ? "403 Forbidden" : "502 Bad Gateway";
			client.write(`HTTP/1.1 ${status}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n`);
			client.destroySoon();
		}

		sockets.slice(1).forEach((socket) => socket.destroy());
	} finally {
		clearTimeout(timer);
	}
});

server.maxConnections = settings.maxConnections;
server.listen(settings.socket, () => print({ ready: true }));

process.stdin.on("close", () => process.exit());
process.stdin.resume();
