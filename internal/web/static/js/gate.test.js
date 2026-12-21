/**
 * Unit tests for gate.js: the forced password-change gate decision.
 */
import test from 'node:test';
import assert from 'node:assert';
import { gateDecision, applyGateDecision } from './gate.js';

test('gateDecision hides the gate while the login form is up, even with cached default status', () => {
    // A 401 shows the login screen while the last good /api/status still reported
    // the default password. The gate must not come back up over the sign-in form,
    // so the decision is 'none' (leave the gate and app inert to the login overlay).
    const status = { console_password_default: true };
    assert.equal(gateDecision({ loginVisible: true, status }), 'none');
});

test('gateDecision shows the gate when the login is down and the password is default', () => {
    assert.equal(gateDecision({ loginVisible: false, status: { console_password_default: true } }), 'show');
});

test('gateDecision shows the gate when the password state is not yet known', () => {
    assert.equal(gateDecision({ loginVisible: false, status: null }), 'show');
});

test('gateDecision hides the gate when the login is down and the password is not default', () => {
    assert.equal(gateDecision({ loginVisible: false, status: { console_password_default: false } }), 'hide');
});

/** A stand-in for the console UI: records gate show/hide calls and screen state. */
function makeUi() {
    return {
        gateVisible: false,
        appInert: false,
        loginVisible: false,
        showGateCalls: 0,
        hideGateCalls: 0,
        showGate() {
            this.showGateCalls++;
            this.gateVisible = true;
            this.appInert = true;
        },
        hideGate() {
            this.hideGateCalls++;
            this.gateVisible = false;
            this.appInert = false;
        },
    };
}

test('401 with cached default status: the gate never re-covers the login form', () => {
    // Start: status loaded once and reported the default, so the console is gated.
    const ui = makeUi();
    applyGateDecision(gateDecision({ loginVisible: false, status: { console_password_default: true } }), ui);
    assert.equal(ui.gateVisible, true);
    assert.equal(ui.appInert, true);

    // A 401 (e.g. another session changed the password): fetchWithAuth hides the
    // gate and shows the login screen; the login overlay makes the app inert.
    ui.hideGate();
    ui.loginVisible = true;
    ui.appInert = true;
    const hideCallsAfterLogin = ui.hideGateCalls;

    // The next status refresh fails, and its failure path re-evaluates the gate
    // against the cached default-password status.
    const decision = gateDecision({ loginVisible: ui.loginVisible, status: { console_password_default: true } });
    applyGateDecision(decision, ui);

    assert.equal(decision, 'none');
    assert.equal(ui.loginVisible, true, 'the login screen must stay visible');
    assert.equal(ui.gateVisible, false, 'the forced-password screen must stay hidden');
    assert.equal(ui.appInert, true, 'the app must remain inert while login is up');
    assert.equal(ui.showGateCalls, 1, 'only the initial gate-up should have happened');
    assert.equal(ui.hideGateCalls, hideCallsAfterLogin, 'the 401 path must not hide anything extra');
});