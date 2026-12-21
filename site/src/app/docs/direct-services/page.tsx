import type { Metadata } from "next";
import Link from "next/link";
import { CodePanel, DocsHero, DocsPageLayout } from "@/components/site-shell";

export const metadata: Metadata = {
  title: "TCP, UDP, TURN and workers",
  description: "Publish TCP or UDP sockets directly on the Docker host, run a Coturn TURN server, or deploy a background worker with no ports.",
  alternates: { canonical: "/docs/direct-services" },
};

const modes = [
  ["tcp", "One TCP listener", "host_port → service_port over TCP"],
  ["udp", "One UDP listener", "host_port → service_port over UDP"],
  ["tcp+udp", "The same port on both protocols", "TCP and UDP on host_port"],
  ["turn", "Coturn with the coturn buildpack", "TCP and UDP listener, plus a UDP relay range"],
  ["worker", "Queue consumers, schedulers, bots", "No published ports"],
];

export default function DirectServicesPage() {
  return (
    <DocsPageLayout currentPath="/docs/direct-services" hero={<DocsHero title="TCP, UDP, TURN and workers" summary="Run services that do not speak HTTP. Relay publishes the socket directly on the Docker host, or runs the container with no ports at all." />}>
      <section id="modes">
        <h2>Choose a service mode</h2>
        <p>Use one of these modes when an app is not an HTTP site. Set <code>protocol</code> in <code>relay.config.json</code> or pass <code>--protocol</code> to <code>relay deploy</code>. Leave it unset for normal HTTP apps.</p>
        <div className="docs-table-wrap" role="region" aria-label="Direct service modes" tabIndex={0}>
          <table className="docs-table">
            <thead><tr><th scope="col">protocol</th><th scope="col">Use it for</th><th scope="col">What Relay publishes</th></tr></thead>
            <tbody>{modes.map(([mode, use, publish]) => <tr key={mode}><th scope="row"><code>{mode}</code></th><td>{use}</td><td>{publish}</td></tr>)}</tbody>
          </table>
        </div>
        <p>Direct modes need the Docker engine on an updated Linux agent. Deploy each service as its own project. The Relay dashboard and API stay on HTTPS; only the app&apos;s own port is published raw.</p>
      </section>

      <section id="deploy">
        <h2>Deploy a socket service</h2>
        <p>Your app must listen on all interfaces (<code>0.0.0.0</code>) on <code>service_port</code>. Relay also passes that port as <code>PORT</code>. <code>host_port</code> is the public port on the server. If you set only one of them, Relay uses it for both.</p>
        <CodePanel label="relay.config.json" code={`{
  "protocol": "tcp+udp",
  "service_port": 9200
}`} />
        <CodePanel label="Inside your app folder" code={`relay deploy --app sockets --env prod --branch main --engine docker

# Or choose everything with flags
relay deploy --protocol tcp --service-port 9000 --host-port 19000
relay deploy --protocol udp --service-port 9200
relay deploy --protocol worker`} />
        <p>Host ports must be in the range 1024–65535. Clients connect to the server&apos;s IP address, or to a DNS record that points straight at it. An HTTP proxy or CDN in front of the server cannot forward these sockets. Open the port in the host firewall.</p>
        <p>The repository&apos;s <code>examples/</code> folder has working projects: <code>go-sockets</code> (TCP and UDP echo on 9200), <code>cpp-tcp</code> (a C++ TCP greeter on 9300, built without a Dockerfile) and <code>coturn</code>.</p>
      </section>

      <section id="security">
        <h2>Secure a direct port</h2>
        <p>Published sockets bypass nginx, Relay Login, HTTPS termination, and HTTP access rules. Your application must handle its own authentication and encryption. For that reason, Relay only publishes TCP and UDP ports from a lane whose access policy is <strong>public</strong>. Restrict who can connect with host firewall rules.</p>
        <p>A worker publishes nothing, so it can run in any lane.</p>
      </section>

      <section id="turn">
        <h2>Run a TURN server</h2>
        <p>The <code>coturn</code> buildpack runs Coturn with shared-secret (TURN REST) authentication. You must opt in with <code>kind</code> and <code>protocol</code>. Give it its own app, separate from your signalling service.</p>
        <CodePanel label="relay.config.json" code={`{ "kind": "coturn", "protocol": "turn", "service_port": 3478 }`} />
        <p>Add these lane secrets before the first deploy. Coturn reads them when it starts, and they are kept out of build layers, process arguments, and logs.</p>
        <div className="docs-table-wrap" role="region" aria-label="TURN secrets" tabIndex={0}>
          <table className="docs-table">
            <thead><tr><th scope="col">Key</th><th scope="col">Value</th></tr></thead>
            <tbody>
              <tr><th scope="row"><code>TURN_SECRET</code></th><td>Random hex or base64 string, at least 32 characters. It must match your signalling service&apos;s TURN REST secret.</td></tr>
              <tr><th scope="row"><code>TURN_HOST</code></th><td>Public TURN hostname. It is also used as the realm.</td></tr>
              <tr><th scope="row"><code>TURN_EXTERNAL_IP</code></th><td>The single public IPv4 address that maps to the Docker host.</td></tr>
              <tr><th scope="row"><code>RELAY_TURN_MIN_PORT</code>, <code>RELAY_TURN_MAX_PORT</code></th><td>Optional UDP relay range. Default 49160–49200, at most 512 ports, and it must not include the listener port.</td></tr>
            </tbody>
          </table>
        </div>
        <CodePanel label="Inside the TURN app folder" code={`relay secrets add --key TURN_SECRET --value "$(openssl rand -hex 32)"
relay secrets add --key TURN_HOST --value turn.example.com
relay secrets add --key TURN_EXTERNAL_IP --value 203.0.113.10
relay deploy --app media-turn --env prod --branch main --engine docker`} />
        <p>Open the listener (TCP and UDP) and the whole UDP relay range in the firewall. Keep port numbers unchanged across NAT. Give browsers short-lived credentials from your signalling service, with URLs such as <code>turn:turn.example.com:3478?transport=udp</code>. To run a second TURN server on the same host, give it a different listener and relay range.</p>
        <p>This preset does not set up IPv6 or more than one public address. It also refuses to relay to private and loopback ranges. To confirm it works, check for a <code>relay</code> candidate and real media flow from a client on another network.</p>
        <h3 id="turn-tls">TURN over TLS</h3>
        <p>Networks that only allow HTTPS block plain TURN. To accept <code>turns:</code> connections, add <code>TURN_TLS_CERT</code> and <code>TURN_TLS_KEY</code>: the certificate chain for <code>TURN_HOST</code> and its private key, as PEM text or base64-encoded PEM. <code>RELAY_TURN_TLS_PORT</code> sets the public port. It defaults to 5349, and <code>443</code> is allowed.</p>
        <CodePanel label="Inside the TURN app folder" code={`relay secrets add --key TURN_TLS_CERT --value "$(base64 < fullchain.pem | tr -d '\\n')"
relay secrets add --key TURN_TLS_KEY --value "$(base64 < privkey.pem | tr -d '\\n')"
relay secrets add --key RELAY_TURN_TLS_PORT --value 443
relay restart`} />
        <p>Only one process can hold port 443 per IP address. If Relay&apos;s HTTPS proxy already uses it on this server, give TURN a second IP address or a separate host. Add <code>turns:turn.example.com:443?transport=tcp</code> to the URLs you give clients. Certificates are not renewed automatically: update both secrets and run <code>relay restart</code> before the certificate expires.</p>
      </section>

      <section id="rollouts">
        <h2>Readiness and rollouts</h2>
        <p>Relay decides a new container is ready in this order:</p>
        <ol className="mcp-step-list">
          <li>If the image defines a Docker <code>HEALTHCHECK</code>, Relay waits for it to report healthy.</li>
          <li>For TCP, Relay waits until the port accepts a connection or is listening on a container interface.</li>
          <li>For UDP, Relay checks that a socket is bound on a non-loopback address inside the container.</li>
          <li>For a worker, Relay waits until the container has stayed up for a short time.</li>
        </ol>
        <p>Relay reads the container&apos;s sockets through <code>/proc</code> when it runs on the same Linux host as Docker. With a remote Docker host or Docker Desktop, it runs a short-lived helper container in the app&apos;s network namespace instead. Set <code>RELAY_PROBE_IMAGE</code> on the agent to replace the default <code>busybox:1.36</code> helper.</p>
        <p>These checks show the process is listening. They do not test what it does. Add a <code>HEALTHCHECK</code> to test the application itself.</p>
        <p>By default a host port can only belong to one container, so a deploy stops the old container before starting the new one. Expect a short outage, and existing connections will drop. If the new container fails its checks, Relay tries to restart the previous one. TURN servers always deploy this way.</p>
      </section>

      <section id="zero-downtime">
        <h2>Zero-downtime deploys</h2>
        <p>For <code>tcp</code>, <code>udp</code> and <code>tcp+udp</code>, set <code>zero_downtime</code> to put a small Relay-managed nginx proxy in front of the port.</p>
        <CodePanel label="relay.config.json" code={`{
  "protocol": "tcp",
  "service_port": 9000,
  "zero_downtime": true,
  "drain_seconds": 120
}`} />
        <p>Each deploy starts the new release next to the old one and checks it. Only then does the proxy send new connections to it. If the new release fails, clients are not affected.</p>
        <ul className="mcp-step-list" style={{ listStyle: "disc" }}>
          <li><strong>TCP:</strong> existing connections stay on the old release until they close or <code>drain_seconds</code> passes (default 60, maximum 3600).</li>
          <li><strong>UDP:</strong> datagrams go to the new release at once. The app must accept a client it has not seen before.</li>
          <li><strong>Client addresses:</strong> the app sees the proxy&apos;s address. For TCP, <code>&quot;proxy_protocol&quot;: true</code> sends the real address in a PROXY protocol v1 header, which the app must parse. UDP apps cannot see client addresses behind the proxy.</li>
        </ul>
        <p>The first deploy after you turn it on moves the port from the app to the proxy, which causes one short interruption. Turning it off does the same in reverse.</p>
      </section>

      <section id="limits">
        <h2>Limits and switching modes</h2>
        <ul className="mcp-step-list" style={{ listStyle: "disc" }}>
          <li>One replica only. Variants, session routing, traffic splitting, and <code>readiness_path</code> are not available.</li>
          <li>HTTP hostnames cannot be attached to a direct lane.</li>
          <li>Changing the mode, ports, or engine of a running direct lane in the dashboard settings is refused. Stop the lane first, or deploy the change.</li>
        </ul>
        <p>To move an existing lane between HTTP and a direct mode, deploy with <code>--switch-mode</code>. Relay stops the lane&apos;s app containers, removes its HTTP hostnames and any draining release, and deploys in the new mode. Databases and other companions keep running. In a terminal, <code>relay deploy</code> notices when a switch is needed and asks before uploading anything.</p>
        <CodePanel label="Inside your app folder" code={`relay deploy --protocol tcp --service-port 9000 --switch-mode   # HTTP to TCP
relay deploy --mode port --switch-mode                          # back to HTTP`} />
        <p>A switch never changes the lane&apos;s access policy. Publishing raw ports still needs a public lane. For HTTP routing, see <Link className="docs-text-link" href="/docs/previews">routing and app access</Link>.</p>
      </section>
    </DocsPageLayout>
  );
}
