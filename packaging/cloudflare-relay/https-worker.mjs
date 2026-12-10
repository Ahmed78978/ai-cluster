const originRoute = "/_aicluster/origin";
const originKey = "origin";
const leaseSeconds = 20 * 60;
const maxOriginBody = 256;
const relayRoute = /^\/v1\/(?:worker|connect)\/(?!controller$)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const quickOrigin = /^https:\/\/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.trycloudflare\.com$/;
const bearerToken = /^Bearer [0-9a-f]{64}$/;
const secretKey = /^[0-9a-f]{64}$/;
const encoder = new TextEncoder();

function validOrigin(value) {
    return typeof value === "string" && value === value.trim() && quickOrigin.test(value);
}

function matchesOriginKey(authorization, secret) {
    return typeof secret === "string" && secret.length === 64 && secretKey.test(secret) &&
        crypto.subtle.timingSafeEqual(encoder.encode(authorization.slice(7)), encoder.encode(secret));
}

function reply(status, message = null) {
    return new Response(message, {
        status,
        headers: {
            "Cache-Control": "no-store",
            "X-Content-Type-Options": "nosniff",
        },
    });
}

async function readOrigin(request) {
    const mediaType = request.headers.get("Content-Type")?.split(";")[0].trim().toLowerCase();
    if (mediaType !== "application/json" || !request.body) {
        return null;
    }
    const body = request.body.getReader();
    const bytes = new Uint8Array(maxOriginBody);
    let size = 0;
    try {
        for (;;) {
            const { done, value } = await body.read();
            if (done) {
                break;
            }
            if (size + value.length > bytes.length) {
                await body.cancel();
                return null;
            }
            bytes.set(value, size);
            size += value.length;
        }
        const parsed = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(0, size)));
        if (!parsed || Object.keys(parsed).length !== 1 || !validOrigin(parsed.origin)) {
            return null;
        }
        return parsed.origin;
    } catch {
        return null;
    } finally {
        body.releaseLock();
    }
}

async function updateOrigin(request, env, authorization) {
    if (request.method !== "PUT") {
        return reply(405, "Method not allowed");
    }
    const secret = env.AICLUSTER_ORIGIN_KEY;
    if (typeof secret !== "string" || secret.length !== 64 || !secretKey.test(secret) || !env.AICLUSTER_ROUTE) {
        return reply(503, "Relay routing unavailable");
    }
    if (!bearerToken.test(authorization) || !matchesOriginKey(authorization, secret)) {
        return reply(401, "Origin authorization required");
    }
    const origin = await readOrigin(request);
    if (!origin) {
        return reply(400, "Invalid origin registration");
    }
    const route = { origin, expiresAt: Date.now() + leaseSeconds * 1000 };
    try {
        await env.AICLUSTER_ROUTE.put(originKey, JSON.stringify(route), { expirationTtl: leaseSeconds });
        return reply(204);
    } catch {
        return reply(503, "Relay routing unavailable");
    }
}

async function proxyRelay(request, env, path, authorization) {
    if (request.method !== "GET") {
        return reply(405, "Method not allowed");
    }
    if (!bearerToken.test(authorization) || matchesOriginKey(authorization, env.AICLUSTER_ORIGIN_KEY)) {
        return reply(401, "AI Cluster authorization required");
    }
    if (request.headers.get("Upgrade")?.toLowerCase() !== "websocket") {
        return reply(426, "WebSocket upgrade required");
    }
    try {
        const route = await env.AICLUSTER_ROUTE.get(originKey, { type: "json", cacheTtl: 30 });
        if (!route || !validOrigin(route.origin) ||
            !Number.isSafeInteger(route.expiresAt) || route.expiresAt <= Date.now()) {
            return reply(503, "Relay routing unavailable");
        }
        const headers = new Headers({ Authorization: authorization, Upgrade: "websocket" });
        for (const name of ["Origin", "Sec-WebSocket-Protocol"]) {
            const value = request.headers.get(name);
            if (value !== null) {
                headers.set(name, value);
            }
        }
        const upstream = new Request(route.origin + path, { headers, redirect: "manual", cache: "no-store" });
        const response = await fetch(upstream);
        if (response.status === 101 && response.webSocket) {
            return response;
        }
        await response.body?.cancel();
        if (response.status === 401 || response.status === 403) {
            return reply(response.status, "AI Cluster authorization required");
        }
        if (response.status === 409 || response.status === 503) {
            return reply(response.status, "Worker unavailable");
        }
        return reply(502, "Relay upgrade unavailable");
    } catch {
        return reply(503, "Relay routing unavailable");
    }
}

export default {
    async fetch(request, env) {
        const url = new URL(request.url);
        if (request.url.includes("?") || request.url.includes("#")) {
            return reply(404, "Not found");
        }
        const authorization = request.headers.get("Authorization") ?? "";
        if (url.pathname === originRoute) {
            return updateOrigin(request, env, authorization);
        }
        if (!relayRoute.test(url.pathname)) {
            return reply(404, "Not found");
        }
        return proxyRelay(request, env, url.pathname, authorization);
    },
};
