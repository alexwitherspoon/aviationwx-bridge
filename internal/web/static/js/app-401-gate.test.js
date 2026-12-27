/**
 * Integration test for the console 401 path.
 *
 * app.js is a plain (non-module) script, so it is loaded into an isolated vm
 * context with a minimal DOM and fetch shim. The test drives the real
 * refreshStatus() -> api() -> fetchWithAuth() -> updateForcePasswordGate()
 * -> gateDecision()/applyGateDecision() chain, so a regression in the 401
 * handling (the gate re-covering the login form, or the app losing inert)
 * fails this test. Pure gate logic is covered separately in gate.test.js.
 */
import test from 'node:test';
import assert from 'node:assert';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import vm from 'node:vm';
import { gateDecision, applyGateDecision } from './gate.js';

const appJsPath = path.join(path.dirname(fileURLToPath(import.meta.url)), 'app.js');
const appJsSource = readFileSync(appJsPath, 'utf8');

/** Minimal element stand-in: the paths under test touch style, the inert
 *  attribute, classList, textContent, focus, and value. */
function makeElement(id) {
    return {
        id,
        style: {},
        value: '',
        textContent: '',
        _attributes: new Map(),
        classList: {
            _set: new Set(),
            add(c) { this._set.add(c); },
            remove(c) { this._set.delete(c); },
            contains(c) { return this._set.has(c); },
        },
        setAttribute(name, value) { this._attributes.set(name, value); },
        removeAttribute(name) { this._attributes.delete(name); },
        hasAttribute(name) { return this._attributes.has(name); },
        focus() {},
    };
}

const ELEMENT_IDS = [
    'app', 'loginScreen', 'forcePasswordScreen', 'signOutLink', 'loginUsername',
    'loginPassword', 'loginError', 'statusDot', 'statusText', 'forcePassword',
    'forcePasswordConfirm', 'forcePasswordError',
];

/**
 * Load app.js in a fresh vm context wired to a minimal DOM.
 *
 * @param {object} opts
 * @param {(url: string) => Promise<object>} opts.fetchImpl  fetch stand-in.
 * @param {object|null} opts.cachedStatus  value for the module-level `status`.
 * @returns {{sandbox: object, el: (id: string) => object, fetchCount: () => number}}
 */
function loadConsoleApp({ fetchImpl, cachedStatus }) {
    const elements = new Map(ELEMENT_IDS.map((id) => [id, makeElement(id)]));
    const el = (id) => elements.get(id);

    // Start from a gated default-password console: the forced-change gate is up,
    // the app is inert, and the login form is not shown. A 401 must flip this to
    // login-up with the gate hidden; a network failure must keep the gate up.
    el('forcePasswordScreen').style.display = 'flex';
    el('app').setAttribute('inert', '');
    el('loginScreen').style.display = 'none';

    let fetchCount = 0;
    const fetch = async (url) => {
        fetchCount++;
        return fetchImpl(url, fetchCount);
    };

    const sandbox = {
        document: {
            getElementById: (id) => el(id) || null,
            addEventListener: () => {},
        },
        fetch,
        console: { error: () => {}, log: () => {}, warn: () => {} },
        // Never fire the 30s polling loop or any deferred work.
        setInterval: () => 0,
        clearInterval: () => {},
        setTimeout: () => 0,
        clearTimeout: () => {},
        location: { reload: () => {} },
        addEventListener: () => {},
        // Exposed on window (window === globalThis in the browser, so the app reads
        // these as window.*).
        gateDecision,
        applyGateDecision,
        isConsoleAuthenticated: (u, p) => Boolean(u && p),
        buildBasicAuthHeaders: (u, p) => (u && p ? { Authorization: `Basic ${u}:${p}` } : {}),
        encodeBasicAuthHeader: (u, p) => `Basic ${u}:${p}`,
    };
    sandbox.window = sandbox;

    const context = vm.createContext(sandbox);
    vm.runInContext(appJsSource, context);
    if (cachedStatus !== undefined) {
        // `status` is a top-level binding in app.js; seed it the way a prior
        // successful /api/status would have.
        vm.runInContext(`status = ${JSON.stringify(cachedStatus)};`, context);
    }
    return { sandbox, el, fetchCount: () => fetchCount };
}

test('refreshStatus through a 401: login up, gate hidden, app stays inert', async () => {
    const unauthorized = () => ({
        status: 401,
        ok: false,
        text: async () => 'unauthorized',
        json: async () => { throw new Error('no body'); },
    });
    const { sandbox, el, fetchCount } = loadConsoleApp({
        fetchImpl: async () => unauthorized(),
        cachedStatus: { console_password_default: true },
    });

    // An authenticated session whose status refresh now returns 401 (e.g. another
    // session rotated the password).
    sandbox.setWebUsername('admin');
    sandbox.setWebPassword('old-password');

    const loaded = await sandbox.refreshStatus();
    assert.equal(loaded, false, 'a 401 status refresh must report failure');
    assert.equal(fetchCount(), 1, 'exactly one /api/status request');

    // The login overlay is up, the forced-change gate is not stacked over it, and
    // the app is inert (Tab cannot reach controls behind the login form).
    assert.equal(el('loginScreen').style.display, 'flex', 'login screen is visible');
    assert.equal(el('forcePasswordScreen').style.display, 'none', 'gate stays hidden under login');
    assert.ok(el('app').hasAttribute('inert'), 'app remains inert while login is up');
    assert.ok(
        el('loginError').textContent.includes('session expired'),
        'the operator is told the session expired',
    );
});

test('refreshStatus through a network failure while gated: the gate stays up', async () => {
    const { sandbox, el } = loadConsoleApp({
        fetchImpl: async () => { throw new Error('network down'); },
        cachedStatus: { console_password_default: true },
    });

    sandbox.setWebUsername('admin');
    sandbox.setWebPassword('old-password');

    const loaded = await sandbox.refreshStatus();
    assert.equal(loaded, false, 'a failed status refresh reports failure');

    // Without a status we cannot confirm the password is not the default, and the
    // login form is not up, so the console stays gated. This is the contrast that
    // shows the gate decision is real, not trivially hidden on every failure.
    assert.equal(el('loginScreen').style.display, 'none', 'login screen stays down');
    assert.equal(el('forcePasswordScreen').style.display, 'flex', 'gate stays up');
    assert.ok(el('app').hasAttribute('inert'), 'app remains inert while gated');
});