/**
 * Forced-password gate decision.
 *
 * Decides whether the forced password-change screen should be shown, hidden, or
 * left alone given the current auth and status state. Kept as a pure function so
 * the console logic is testable without a DOM.
 *
 * - 'show': the console password is the shipped default (or its state is not yet
 *   known), so the operator must set a real password and the console stays gated.
 * - 'hide': a status check confirmed the password is not the default; the console
 *   is usable.
 * - 'none': the login form is up (e.g. after a 401), so the gate must stay hidden
 *   and app inert must be left to the login overlay.
 */
export function gateDecision({ loginVisible, status }) {
    if (loginVisible) {
        return 'none';
    }
    if (!status || status.console_password_default) {
        return 'show';
    }
    return 'hide';
}

/**
 * Apply a gate decision to the console UI. 'show' brings up the forced password
 * screen (which also makes the app inert); 'hide' clears it. 'none' touches
 * neither: the login overlay already blocks interaction and keeps the app inert,
 * and stacking the gate over it would cover the sign-in form.
 */
export function applyGateDecision(decision, ui) {
    if (decision === 'show') {
        ui.showGate();
    } else if (decision === 'hide') {
        ui.hideGate();
    }
    return decision;
}