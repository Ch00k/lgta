// Starts the agent in a container without a network, and carries connections from a port on its loopback address to the
// unix socket of the proxy, because the agents can use a proxy only over TCP. The arguments are the port, the socket and
// the agent's command. It passes on signals to the agent and ends with its exit code.
//
// When lgta is killed, the proxy stops, and the agent would try for minutes to reach its model. So this ends too,
// which ends the container. lgta itself notices sooner and says why.

import { spawn } from "node:child_process";
import net from "node:net";
import { constants } from "node:os";

const [port, socket, command, ...args] = process.argv.slice(1);

const ABANDONED_AFTER = 5000;

const server = net.createServer((client) => {
	const proxy = net.connect(socket);

	proxy.on("error", (error) => {
		if (error.code === "ECONNREFUSED") {
			setTimeout(() => process.exit(1), ABANDONED_AFTER);
		}
	});

	for (const [from, to] of [
		[client, proxy],
		[proxy, client],
	]) {
		from.on("error", () => to.destroy());
		from.on("close", () => to.destroySoon());
		from.pipe(to);
	}
});

server.listen(Number(port), "127.0.0.1", () => {
	const agent = spawn(command, args, { stdio: "inherit" });

	for (const signal of ["SIGINT", "SIGTERM"]) {
		process.on(signal, () => agent.kill(signal));
	}

	agent.on("error", (error) => {
		console.error(error.message);
		process.exit(127);
	});
	agent.on("exit", (code, signal) => process.exit(code ?? 128 + constants.signals[signal]));
});
