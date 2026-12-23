/* Micropod's own icons, from docs/design/2026-10-01-micropod/icons. */
const I = {
 "activity": "<path d=\"M3 12h4l3-9 4 18 3-9h4\"/>",
 "workloads": "<rect x=\"3\" y=\"3\" width=\"5\" height=\"5\" rx=\"1\"/><rect x=\"3\" y=\"9.5\" width=\"5\" height=\"5\" rx=\"1\"/><rect x=\"3\" y=\"16\" width=\"5\" height=\"5\" rx=\"1\"/><path d=\"M11 5.5h10M11 12h10M11 18.5h10\"/>",
 "microvm": "<rect x=\"3\" y=\"3\" width=\"18\" height=\"15\" rx=\"2\"/><rect x=\"8.5\" y=\"7\" width=\"7\" height=\"7\" rx=\"1\"/><path d=\"M12 18v3M8 21h8M6 10.5h2.5M15.5 10.5H18\"/>",
 "images": "<rect x=\"5\" y=\"3\" width=\"16\" height=\"16\" rx=\"2\"/><path d=\"M17 21H5a2 2 0 0 1-2-2V7\"/><rect x=\"9\" y=\"7\" width=\"8\" height=\"8\" rx=\"1\"/><path d=\"M9 10h8M13 7v3\"/>",
 "cache": "<rect x=\"3\" y=\"4\" width=\"18\" height=\"16\" rx=\"2\"/><path d=\"m7 8 3 3-3 3m5-6 3 3-3 3M6 17h12\"/>",
 "storage": "<ellipse cx=\"12\" cy=\"5.5\" rx=\"9\" ry=\"2.5\"/><path d=\"M3 5.5v13C3 19.9 7 21 12 21s9-1.1 9-2.5v-13M3 12c0 1.4 4 2.5 9 2.5s9-1.1 9-2.5\"/>",
 "terminal": "<rect x=\"3\" y=\"4\" width=\"18\" height=\"16\" rx=\"2\"/><path d=\"m7 9 3 3-3 3M13 15h4\"/>",
 "settings": "<polygon points=\"12.000,3.000 13.756,3.173 14.832,5.163 16.111,5.847 18.364,5.636 19.483,7.000 18.837,9.168 19.258,10.556 21.000,12.000 20.827,13.756 18.837,14.832 18.153,16.111 18.364,18.364 17.000,19.483 14.832,18.837 13.444,19.258 12.000,21.000 10.244,20.827 9.168,18.837 7.889,18.153 5.636,18.364 4.517,17.000 5.163,14.832 4.742,13.444 3.000,12.000 3.173,10.244 5.163,9.168 5.847,7.889 5.636,5.636 7.000,4.517 9.168,5.163 10.556,4.742\"/><circle cx=\"12\" cy=\"12\" r=\"3\"/>",
 "container": "<path d=\"m12 3 9 4.5v9L12 21l-9-4.5v-9L12 3Z M3 7.5l9 4.5 9-4.5 M12 12v9\"/>",
 "network": "<circle cx=\"12\" cy=\"5\" r=\"2\"/><circle cx=\"5\" cy=\"19\" r=\"2\"/><circle cx=\"19\" cy=\"19\" r=\"2\"/><path d=\"M12 7v5H5v5M12 12h7v5\"/>",
 "search": "<circle cx=\"10.5\" cy=\"10.5\" r=\"7.5\"/><path d=\"m16 16 5 5\"/>",
 "play": "<path d=\"m7 4 14 8-14 8V4Z\"/>",
 "stop": "<rect x=\"5\" y=\"5\" width=\"14\" height=\"14\" rx=\"1.5\"/>",
 "restart": "<path d=\"M19.5 8a8.5 8.5 0 1 0 .5 7M20.5 3.5v5h-5\"/>",
 "logs": "<rect x=\"3\" y=\"3\" width=\"18\" height=\"18\" rx=\"2\"/><path d=\"M6 7h1M10 7h8M6 12h1M10 12h8M6 17h1M10 17h5\"/>",
 "cpu": "<rect x=\"7\" y=\"7\" width=\"10\" height=\"10\" rx=\"1.5\"/><rect x=\"10\" y=\"10\" width=\"4\" height=\"4\" rx=\".5\"/><path d=\"M9 3v4M15 3v4M9 17v4M15 17v4M3 9h4M3 15h4M17 9h4M17 15h4\"/>",
 "memory": "<rect x=\"3\" y=\"7\" width=\"18\" height=\"10\" rx=\"1.5\"/><rect x=\"6\" y=\"10\" width=\"4\" height=\"4\" rx=\".5\"/><rect x=\"14\" y=\"10\" width=\"4\" height=\"4\" rx=\".5\"/><path d=\"M6 17v4M9 17v4M12 17v4M15 17v4M18 17v4\"/>",
 "stack": "<path d=\"m12 3 9 4.5-9 4.5-9-4.5L12 3ZM3 12l9 4.5 9-4.5M3 16.5l9 4.5 9-4.5\"/>",
 "external-link": "<path d=\"M13 3h8v8M21 3 11 13M10 3H5a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-5\"/>",
 "download": "<path d=\"M12 3v12m-5-5 5 5 5-5M3 16v3a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-3\"/>",
 "cache-pin": "<rect x=\"3\" y=\"4\" width=\"18\" height=\"16\" rx=\"2\"/><path d=\"M9 7h6M10 7v4l-2 3h8l-2-3V7M12 14v3\"/>",
 "cache-clean": "<rect x=\"3\" y=\"4\" width=\"18\" height=\"16\" rx=\"2\"/><path d=\"m13 7-5 5m-1-1 6 4-3 3-5-4 2-3ZM8 14l3 2M6.5 15.5l3 2\"/>"
};
export const icon = n => `<svg class="ic" viewBox="0 0 24 24" aria-hidden="true">${I[n] || ''}</svg>`;
