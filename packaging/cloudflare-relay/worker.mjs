const relayRoute = /^\/v1\/(?:worker|connect)\/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const bearerToken = /^Bearer [0-9a-f]{64}$/;

function reply(message, status) {
    return new Response(message, {
        status,
        headers: { "Cache-Control": "no-store" },
    });
}

export default {
    async fetch(request, env) {
        const url = new URL(request.url);
        if (url.search || !relayRoute.test(url.pathname)) {
            return reply("Not found", 404);
        }
        if (request.method !== "GET") {
            return reply("Method not allowed", 405);
        }
        const authorization = request.headers.get("Authorization") ?? "";
        if (!bearerToken.test(authorization)) {
            return reply("AI Cluster authorization required", 401);
        }
        if (request.headers.get("Upgrade")?.toLowerCase() !== "websocket") {
            return reply("WebSocket upgrade required", 426);
        }

        // The VPC Service binding restricts the origin to the controller relay port.
        const upstream = new Request("http://127.0.0.1:7445" + url.pathname, {
            headers: { Authorization: authorization, Upgrade: "websocket" },
            redirect: "manual",
        });
        try {
            // Return the response directly so Cloudflare can pass the WebSocket through.
            return await env.AICLUSTER_RELAY.fetch(upstream);
        } catch {
            return reply("AI Cluster relay unavailable", 503);
        }
    },
};
