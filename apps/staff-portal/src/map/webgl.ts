// WebGL capability probe for the MapLibre branch map.
//
// MapLibre GL requires WebGL. Older staff devices / locked-down browsers /
// some VM display drivers have none, so BranchMap degrades gracefully to
// the SVG schematic instead of crashing. Kept as a separate function so the
// decision is unit-testable and the fallback is an explicit product choice,
// not an accident.
export function supportsWebGL(): boolean {
  try {
    const canvas = document.createElement('canvas');
    return !!(
      canvas.getContext('webgl2') ||
      canvas.getContext('webgl') ||
      // Legacy Edge/IE11 name; harmless on modern browsers.
      canvas.getContext('experimental-webgl' as 'webgl')
    );
  } catch {
    return false;
  }
}
