import assert from "node:assert/strict";
import { timingSafeEqual } from "node:crypto";
import { test } from "node:test";
import worker from "./https-worker.mjs";

// Workers exposes this extension on SubtleCrypto. Use Node's implementation
// while exercising the standard Request and Response types locally.
if (typeof crypto.subtle.timingSafeEqual !== "function") {
    Object.defineProperty(crypto.subtle, "timingSafeEqual", { value: timingSafeEqual });
}

const controlKey = "a".repeat(64);
const relayKey = "b".repeat(64);
const validOrigin = "https://sample-proof.trycloudflare.com";
const endpoint = "https://relay.example.test";

function bindings() {
    let route;
    return {
        AICLUSTER_ORIGIN_KEY: controlKey,
        AICLUSTER_ROUTE: {
            async put(key, value, options) {
                assert.equal(key, "origin");
                assert.equal(options.expirationTtl, 1200);
                route = JSON.parse(value);
            },
            async get(key, options) {
                assert.equal(key, "origin");
                assert.deepEqual(options, { type: "json", cacheTtl: 30 });
                return route;
            },
        },
    };
}

function publish(env, origin, token = controlKey) {
    return worker.fetch(new Request(endpoint + "/_aicluster/origin", {
        method: "PUT",
        headers: { Authorization: "Bearer " + token, "Content-Type": "application/json" },
        body: JSON.stringify({ origin }),
    }), env);
}

function connect(env, path = "/v1/connect/node-1", headers = {}, method = "GET") {
    return worker.fetch(new Request(endpoint + path, {
        method,
        headers: { Authorization: "Bearer " + relayKey, Upgrade: "websocket", ...headers },
    }), env);
}

test("origin updates require the control key and publish a leased route", async () => {
    const env = bindings();
    assert.equal((await publish(env, validOrigin, relayKey)).status, 401);
    assert.equal((await env.AICLUSTER_ROUTE.get("origin", { type: "json", cacheTtl: 30 })), undefined);
    const started = Date.now();
    const result = await publish(env, validOrigin);
    assert.equal(result.status, 204);
    assert.equal(result.headers.get("Cache-Control"), "no-store");
    assert.equal(await result.text(), "");
    const saved = await env.AICLUSTER_ROUTE.get("origin", { type: "json", cacheTtl: 30 });
    assert.equal(saved.origin, validOrigin);
    assert.ok(saved.expiresAt >= started + 1200000);
});

test("origin updates reject alternate authorities, paths, and oversized input", async () => {
    const env = bindings();
    for (const origin of [
        "http://sample.trycloudflare.com", "https://sample.trycloudflare.com:8443",
        "https://sample.trycloudflare.com/", "https://sample.trycloudflare.com?q=x",
        "https://sample.trycloudflare.com\n", "https://x.y.trycloudflare.com",
        "https://sample.trycloudflare.com.unrelated.example", "https://sample.trycloudflare.com@unrelated.example",
        "https://sample.trycloudflare.com#" + "x".repeat(512),
    ]) {
        const response = await publish(env, origin);
        assert.equal(response.status, 400);
        assert.equal(await response.text(), "Invalid origin registration");
    }
});

test("relay routes require a valid route, bearer shape and WebSocket request", async () => {
    const env = bindings();
    assert.equal((await connect(env)).status, 503);
    assert.equal((await connect(env, "/v1/connect/node-1?a=1")).status, 404);
    assert.equal((await connect(env, "/v1/connect/controller")).status, 404);
    assert.equal((await connect(env, "/v1/worker/node-1/unlisted")).status, 404);
    assert.equal((await connect(env, "/v1/connect/node-1", {}, "POST")).status, 405);
    assert.equal((await connect(env, "/v1/connect/node-1", { Authorization: "" })).status, 401);
    assert.equal((await connect(env, "/v1/connect/node-1", { Authorization: "Bearer " + controlKey })).status, 401);
    assert.equal((await connect(env, "/v1/connect/node-1", { Upgrade: "" })).status, 426);
    env.AICLUSTER_ROUTE.get = async () => ({ origin: validOrigin, expiresAt: Date.now() - 1 });
    assert.equal((await connect(env)).status, 503);
    env.AICLUSTER_ROUTE.get = async () => ({ origin: "https://unrelated.example", expiresAt: Date.now() + 10000 });
    assert.equal((await connect(env)).status, 503);
});

test("forwards the same route and relay bearer and returns the upgrade intact", async (t) => {
    const env = bindings();
    assert.equal((await publish(env, validOrigin)).status, 204);
    const expected = { status: 101, webSocket: {} };
    const fetchMock = t.mock.method(globalThis, "fetch", async (request) => {
        assert.equal(request.url, validOrigin + "/v1/worker/node-1");
        assert.equal(request.method, "GET");
        assert.equal(request.redirect, "manual");
        assert.equal(request.cache, "no-store");
        assert.equal(request.headers.get("Authorization"), "Bearer " + relayKey);
        assert.equal(request.headers.get("Upgrade"), "websocket");
        assert.equal(request.headers.get("Cookie"), null);
        return expected;
    });
    assert.equal(await connect(env, "/v1/worker/node-1", { Cookie: "caller-session=not-for-origin" }), expected);
    assert.equal(fetchMock.mock.callCount(), 1);
});

test("upstream rejection does not forward redirects, credentials or origin hostname", async (t) => {
    const env = bindings();
    assert.equal((await publish(env, validOrigin)).status, 204);
    const fetchMock = t.mock.method(globalThis, "fetch", async (request) => {
        assert.equal(request.redirect, "manual");
        return new Response(validOrigin + " " + relayKey, {
            status: 302, headers: { Location: "https://unrelated.example" },
        });
    });
    const response = await connect(env);
    assert.equal(response.status, 502);
    assert.equal(response.headers.get("Location"), null);
    assert.equal(response.headers.get("Cache-Control"), "no-store");
    assert.equal(await response.text(), "Relay upgrade unavailable");
    assert.equal(fetchMock.mock.callCount(), 1);
});
