/**
 * Pure logic for when to refresh camera preview images. Testable without DOM.
 * Preview should only update when a new successful capture exists (last_success changed).
 */

/**
 * shouldRefreshPreview returns true when the preview should be refreshed because
 * a new successful capture exists (last_success is newer than last displayed).
 * A capture attempt that fails advances last_capture_time but not last_success,
 * so a failing camera never triggers a preview reload.
 * @param {string} cameraId - Camera ID
 * @param {Map<string,number>} lastDisplayedMap - Map of cameraId -> last displayed success timestamp (ms)
 * @param {Object} [status] - Status object with orchestrator.camera_stats
 * @returns {boolean} True if preview should refresh
 */
export function shouldRefreshPreview(cameraId, lastDisplayedMap, status) {
    const camStats = status?.orchestrator?.camera_stats?.find((cs) => cs.camera_id === cameraId);
    const lastSuccess = camStats?.last_success;
    if (!lastSuccess) return false;
    const newSuccessTime = new Date(lastSuccess).getTime();
    // A camera that never captured serializes last_success as Go's zero time
    // (year 0001); the > 0 check also rejects an unparseable value (NaN).
    if (!(newSuccessTime > 0)) return false;

    const lastDisplayed = lastDisplayedMap?.get(cameraId);
    if (lastDisplayed !== undefined && lastDisplayed >= newSuccessTime) {
        return false;
    }
    return true;
}
