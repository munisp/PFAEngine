import * as maplibregl from 'maplibre-gl';
import 'maplibre-gl/dist/maplibre-gl.css';
import { useEffect, useRef } from 'react';
import { NG_CENTER, NG_ZOOM, osmRasterStyle } from './osmStyle';

// RealMap — MapLibre GL map over OSM raster tiles (see osmStyle.ts for the
// self-hosting seam). Renders ranked branch markers with popup distances
// and a dashed query pin; click reports [lat, lng] to the parent which
// re-queries /api/v1/geo/branches/nearest.

export interface MapBranch {
  id: string; name: string; state: string; city: string;
  lat: number; lng: number;
}
export interface MapBranchDistance { branch: MapBranch; distance_km: number }

interface Props {
  nearest: MapBranchDistance[];
  pin: [number, number] | null; // [lat, lng]
  onPick: (lat: number, lng: number) => void;
}

function popupHtml(rank: number, d: MapBranchDistance): string {
  const esc = (s: string) =>
    s.replace(/[&<>"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]!));
  return `<strong>#${rank + 1} ${esc(d.branch.name)}</strong><br/>` +
    `${esc(d.branch.city)}, ${esc(d.branch.state)}<br/>` +
    `${d.distance_km.toFixed(1)} km away`;
}

export default function RealMap({ nearest, pin, onPick }: Props) {
  const containerRef = useRef<HTMLDivElement>(null);
  const mapRef = useRef<maplibregl.Map | null>(null);
  const markersRef = useRef<maplibregl.Marker[]>([]);
  const pinRef = useRef<maplibregl.Marker | null>(null);
  // Latest-callback ref so the click handler never goes stale while the map
  // instance itself is created exactly once.
  const onPickRef = useRef(onPick);
  onPickRef.current = onPick;

  useEffect(() => {
    if (!containerRef.current) return;
    const map = new maplibregl.Map({
      container: containerRef.current,
      style: osmRasterStyle(),
      center: NG_CENTER,
      zoom: NG_ZOOM,
    });
    map.addControl(new maplibregl.NavigationControl(), 'top-right');
    map.on('click', (e: maplibregl.MapMouseEvent) => {
      onPickRef.current(e.lngLat.lat, e.lngLat.lng);
    });
    mapRef.current = map;
    return () => {
      mapRef.current = null;
      map.remove();
    };
  }, []);

  // Sync ranked branch markers (+ popup distances) with `nearest`.
  useEffect(() => {
    const map = mapRef.current;
    if (!map) return;
    for (const m of markersRef.current) m.remove();
    markersRef.current = [];
    nearest.forEach((d, rank) => {
      const { lat, lng } = d.branch;
      if (!lat && !lng) return; // un-geocoded branch — nothing to draw
      const marker = new maplibregl.Marker({ color: rank === 0 ? '#d33' : '#2563eb' })
        .setLngLat([lng, lat])
        .setPopup(new maplibregl.Popup({ offset: 18 }).setHTML(popupHtml(rank, d)))
        .addTo(map);
      markersRef.current.push(marker);
    });
  }, [nearest]);

  // Query pin marker.
  useEffect(() => {
    const map = mapRef.current;
    if (!map) return;
    if (pinRef.current) { pinRef.current.remove(); pinRef.current = null; }
    if (pin) {
      pinRef.current = new maplibregl.Marker({ color: '#d33' })
        .setLngLat([pin[1], pin[0]])
        .addTo(map);
    }
  }, [pin]);

  return (
    <div
      ref={containerRef}
      data-testid="maplibre-container"
      role="application"
      aria-label="Interactive map of Nigeria — click to query the nearest branches"
      style={{ width: '100%', maxWidth: 760, height: 480, border: '1px solid var(--border)', borderRadius: 8 }}
    />
  );
}
