/**
 * Shared web API helpers (testable without DOM).
 */

/**
 * buildBasicAuthHeaders returns the console Authorization header, or {} when the
 * username or password is empty (an empty credential must not send a header).
 * encode builds the Basic Authorization value from a username and password.
 */
export function buildBasicAuthHeaders(username, password, encode) {
    if (!username || !password || typeof encode !== 'function') {
        return {};
    }
    return { Authorization: encode(username, password) };
}

/**
 * isConsoleAuthenticated reports whether both console credentials are present.
 */
export function isConsoleAuthenticated(username, password) {
    return Boolean(username && password);
}