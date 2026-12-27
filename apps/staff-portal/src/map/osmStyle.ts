import type { StyleSpecification } from 'maplibre-gl';

// OSM raster tile style for MapLibre GL.
//
// The default source below is the PUBLIC OpenStreetMap tile CDN — fine for
// dev and low-volume staff tools, but it is governed by the OSM tile usage
// policy (https://operations.osmfoundation.org/policies/tiles/): no heavy
// production use, and attribution is mandatory (kept on the source below).
//
// Self-hosting (production roadmap, see docs/GEOSPATIAL.md): swap `tiles`
// for an internal endpoint — e.g. Martin or pg_tileserv serving vector
// tiles straight off the PostGIS `geo_point` table, or a tileserver-gl /
// switch2osm raster stack. Nothing else in this view changes; the style is
// the only seam. If you serve VECTOR tiles, replace this raster style with
// a vector style document and keep `OSM_ATTRIBUTION`.
export const OSM_TILE_URL = 'https://tile.openstreetmap.org/{z}/{x}/{y}.png';
export const OSM_ATTRIBUTION =
  '&copy; <a href="https://www.openstreetmap.org/copyright">OpenStreetMap</a> contributors';

// Nigeria-centred default view (roughly the country's centroid).
export const NG_CENTER: [number, number] = [8.0, 9.1]; // [lng, lat]
export const NG_ZOOM = 5.1;

export function osmRasterStyle(tiles: string = OSM_TILE_URL): StyleSpecification {
  return {
    version: 8,
    sources: {
      osm: {
        type: 'raster',
        tiles: [tiles],
        tileSize: 256,
        attribution: OSM_ATTRIBUTION,
      },
    },
    layers: [
      { id: 'osm', type: 'raster', source: 'osm', minzoom: 0, maxzoom: 19 },
    ],
  };
}
