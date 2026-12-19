/**
 * Unit tests for gate.js: the forced password-change gate decision.
 */
import test from 'node:test';
import assert from 'node:assert';
import { gateDecision } from './gate.js';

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