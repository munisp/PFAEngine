import { describe, expect, it } from 'vitest';
import { NG_CENTER, NG_ZOOM, osmRasterStyle } from './osmStyle';
import { supportsWebGL } from './webgl';

describe('osmRasterStyle', () => {
  it('is a valid v8 style with a single OSM raster source/layer', () => {
    const style = osmRasterStyle();
    expect(style.version).toBe(8);
    const osm = style.sources.osm as { type: string; tiles?: string[]; attribution?: string };
    expect(osm.type).toBe('raster');
    expect(osm.tiles?.[0]).toContain('tile.openstreetmap.org');
    // OSM tile policy requires attribution — must never be dropped.
    expect(String(osm.attribution)).toContain('OpenStreetMap');
    expect(style.layers).toHaveLength(1);
    expect((style.layers[0] as { source?: string }).source).toBe('osm');
  });

  it('honours a custom tile endpoint (self-host seam)', () => {
    const style = osmRasterStyle('https://tiles.internal/{z}/{x}/{y}.png');
    const osm = style.sources.osm as { tiles?: string[] };
    expect(osm.tiles).toEqual(['https://tiles.internal/{z}/{x}/{y}.png']);
  });

  it('centres on Nigeria', () => {
    expect(NG_CENTER[0]).toBeGreaterThan(2); // lng inside NG bbox
    expect(NG_CENTER[0]).toBeLessThan(15);
    expect(NG_CENTER[1]).toBeGreaterThan(4); // lat inside NG bbox
    expect(NG_CENTER[1]).toBeLessThan(14);
    expect(NG_ZOOM).toBeGreaterThan(3);
  });
});

describe('supportsWebGL', () => {
  it('is false where no DOM/canvas exists (node)', () => {
    // This test file runs in the node environment: document is undefined,
    // the probe must fail closed, not throw.
    expect(supportsWebGL()).toBe(false);
  });
});
