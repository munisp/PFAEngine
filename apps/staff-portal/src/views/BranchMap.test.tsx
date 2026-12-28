// @vitest-environment jsdom
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Api } from '../api';

// --- maplibre-gl mock (jsdom has no WebGL; we never load the real lib) ---
const fakes = vi.hoisted(() => {
  class FakeMap {
    static instances: FakeMap[] = [];
    handlers = new Map<string, (e: unknown) => void>();
    removed = false;
    opts: Record<string, unknown>;
    constructor(opts: Record<string, unknown>) {
      this.opts = opts;
      FakeMap.instances.push(this);
    }
    addControl(): void { /* noop */ }
    on(event: string, fn: (e: unknown) => void): void { this.handlers.set(event, fn); }
    remove(): void { this.removed = true; }
  }
  class FakeMarker {
    static instances: FakeMarker[] = [];
    lngLat: [number, number] | null = null;
    popup: FakePopup | null = null;
    opts: Record<string, unknown>;
    constructor(opts: Record<string, unknown>) { this.opts = opts; }
    setLngLat(ll: [number, number]): this { this.lngLat = ll; return this; }
    setPopup(p: FakePopup): this { this.popup = p; return this; }
    addTo(): this { FakeMarker.instances.push(this); return this; }
    remove(): void { /* noop */ }
  }
  class FakePopup {
    html = '';
    opts: Record<string, unknown>;
    constructor(opts: Record<string, unknown>) { this.opts = opts; }
    setHTML(html: string): this { this.html = html; return this; }
  }
  class FakeNavigationControl { }
  return { FakeMap, FakeMarker, FakePopup, FakeNavigationControl };
});
// BranchMap/RealMap use a namespace import (maplibre-gl v6 has no default
// export); the mock's named exports must line up with the real module.
vi.mock('maplibre-gl', () => ({
  Map: fakes.FakeMap,
  Marker: fakes.FakeMarker,
  Popup: fakes.FakePopup,
  NavigationControl: fakes.FakeNavigationControl,
}));

// Mutable WebGL flag so one file can exercise both map modes.
const webglState = vi.hoisted(() => ({ supported: true }));
vi.mock('../map/webgl', () => ({ supportsWebGL: () => webglState.supported }));

import BranchMap from './BranchMap';

const BRANCHES = [
  { branch: { id: 'b1', name: 'Ikeja', state: 'Lagos', city: 'Ikeja', lat: 6.6, lng: 3.35 }, distance_km: 12.3 },
  { branch: { id: 'b2', name: 'Abuja CBD', state: 'FCT', city: 'Abuja', lat: 9.06, lng: 7.5 }, distance_km: 420.7 },
];
const COVERAGE = { states: [
  { state: 'Lagos', branches: 4, has_geo: 4 },
  { state: 'Borno', branches: 0, has_geo: 0 },
] };

function fakeResponse(body: unknown): Response {
  return {
    ok: true,
    json: async () => body,
    text: async () => JSON.stringify(body),
    headers: { get: () => null },
  } as unknown as Response;
}

function stubFetch() {
  const spy = vi.fn(async (url: string | URL) =>
    fakeResponse(String(url).includes('/coverage') ? COVERAGE : BRANCHES));
  vi.stubGlobal('fetch', spy);
  return spy;
}

const api = new Api('http://portal.test', 'tenant-1');

beforeEach(() => {
  fakes.FakeMap.instances = [];
  fakes.FakeMarker.instances = [];
  webglState.supported = true;
  stubFetch();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('BranchMap with WebGL (MapLibre)', () => {
  it('builds a MapLibre map over an OSM raster style', async () => {
    render(<BranchMap api={api} />);
    await screen.findByTestId('maplibre-container');
    expect(fakes.FakeMap.instances).toHaveLength(1);
    const style = fakes.FakeMap.instances[0].opts.style as {
      sources: { osm: { type: string; tiles: string[] } };
    };
    expect(style.sources.osm.type).toBe('raster');
    expect(style.sources.osm.tiles[0]).toContain('tile.openstreetmap.org');
  });

  it('seeds ranked branch markers with popup distances', async () => {
    render(<BranchMap api={api} />);
    await screen.findByTestId('maplibre-container');
    await waitFor(() => expect(fakes.FakeMarker.instances.length).toBeGreaterThanOrEqual(2));
    const [first] = fakes.FakeMarker.instances;
    expect(first.lngLat).toEqual([3.35, 6.6]);
    expect(first.popup?.html).toContain('#1');
    expect(first.popup?.html).toContain('Ikeja');
    expect(first.popup?.html).toContain('12.3 km');
  });

  it('click-to-query: map click re-queries nearest with coordinates', async () => {
    const fetchSpy = stubFetch();
    render(<BranchMap api={api} />);
    await screen.findByTestId('maplibre-container');
    const click = fakes.FakeMap.instances[0].handlers.get('click');
    expect(click).toBeDefined();
    click!({ lngLat: { lat: 6.5, lng: 3.4 } });
    await screen.findByText(/Nearest branches \(6\.500, 3\.400\)/);
    const calls = fetchSpy.mock.calls.map(c => String(c[0]));
    expect(calls.some(u => u.includes('/api/v1/geo/branches/nearest?lat=6.5&lng=3.4'))).toBe(true);
  });
});

describe('BranchMap without WebGL (SVG fallback)', () => {
  it('renders the schematic and never constructs a MapLibre map', async () => {
    webglState.supported = false;
    render(<BranchMap api={api} />);
    await screen.findByTestId('schematic-map');
    expect(fakes.FakeMap.instances).toHaveLength(0);
    expect(screen.getByText(/Showing a simple map on this device/)).toBeTruthy();
  });

  it('schematic click also queries nearest branches', async () => {
    webglState.supported = false;
    const fetchSpy = stubFetch();
    const { container } = render(<BranchMap api={api} />);
    await screen.findByTestId('schematic-map');
    const svg = container.querySelector('svg')!;
    // jsdom: no layout; getBoundingClientRect returns zeros — stub it.
    svg.getBoundingClientRect = () =>
      ({ left: 0, top: 0, width: 720, height: 560 } as DOMRect);
    svg.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 96, clientY: 200 }));
    await waitFor(() => {
      const calls = fetchSpy.mock.calls.map(c => String(c[0]));
      expect(calls.some(u => u.includes('/api/v1/geo/branches/nearest?lat='))).toBe(true);
    });
  });
});

describe('BranchMap coverage panel', () => {
  it('renders per-state coverage and flags gap states', async () => {
    render(<BranchMap api={api} />);
    // 'Lagos' appears in both the nearest table and the coverage table.
    await screen.findAllByText('Lagos');
    expect((await screen.findAllByText('Lagos')).length).toBeGreaterThanOrEqual(2);
    expect(screen.getByText('Borno')).toBeTruthy();
    expect(screen.getByText(/4\/4 branches geocoded/)).toBeTruthy();
    expect(screen.getByText(/gaps in: Borno/)).toBeTruthy();
  });
});
