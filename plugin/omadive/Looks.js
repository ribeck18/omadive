.pragma library

// Omadive's looks: the companion's characters and color palettes. Picked in
// config.toml with `character` and `palette`; the daemon passes the names in
// status.pill. Unknown names fall back to the first entry (pill, aurora).
//
// Every size is in logical px. A body is drawn in a w x h box (top-left 0,0):
// `path` is its outline, eyes and mouth sit at the given points, `hl` is the
// highlight ellipse [cx, cy, rx, ry]. `cursor` is the matching pointer, drawn
// with its click point at 0,0 in units of about 1/20 of its height.
// Generated from the character exploration designs; edit by hand with care.

var characterNames = ["pill", "raindrop", "octagon", "dots"]
var paletteNames = ["aurora", "iris", "signal", "ember", "bloom", "moss", "mono"]

// c1 light, c2 base, c3 deep, ink: the face.
var palettes = {
  "aurora": {
    "c1": "#A8FFF0",
    "c2": "#2EE6C5",
    "c3": "#0E9C8A",
    "ink": "#062A26"
  },
  "iris": {
    "c1": "#D9D3FF",
    "c2": "#8B7CFF",
    "c3": "#5643D9",
    "ink": "#160F45"
  },
  "signal": {
    "c1": "#B9DDFF",
    "c2": "#3D9BFF",
    "c3": "#1C62C9",
    "ink": "#061C3D"
  },
  "ember": {
    "c1": "#FFD3A8",
    "c2": "#FF8A3D",
    "c3": "#C9501A",
    "ink": "#3A1405"
  },
  "bloom": {
    "c1": "#FFD0E4",
    "c2": "#FF6FAE",
    "c3": "#CC3A7C",
    "ink": "#3D0A22"
  },
  "moss": {
    "c1": "#E6FFBD",
    "c2": "#A6E34A",
    "c3": "#5E9A1E",
    "ink": "#1A2E05"
  },
  "mono": {
    "c1": "#FFFFFF",
    "c2": "#D5DBE3",
    "c3": "#8A94A6",
    "ink": "#11151C"
  }
}

var characters = {
  "pill": {
    "w": 30,
    "h": 46,
    "path": "M 0 15 A 15 15 0 0 1 30 15 L 30 31 A 15 15 0 0 1 0 31 Z",
    "eyeY": 19,
    "eyeDX": 5.3,
    "eyeW": 3.6,
    "eyeH": 5,
    "mouthY": 28,
    "mouthW": 7,
    "hl": [
      7.7,
      12.5,
      4.7,
      7.2
    ],
    "name": "pill",
    "cursor": {
      "style": "soft",
      "path": "M0 0 L0 17 L4 13.6 L6.9 20 L9.6 18.8 L6.8 12.6 L12 12.4 Z",
      "eyes": [
        {
          "x": 2.7,
          "y": 9.6
        },
        {
          "x": 5.4,
          "y": 11.3
        }
      ],
      "eyeR": 0.95,
      "square": false
    }
  },
  "raindrop": {
    "w": 36,
    "h": 46,
    "path": "M 18 0 C 23.76 7.26 36 19.37 36 30.87 A 18 15.13 0 0 1 0 30.87 C 0 19.37 12.24 7.26 18 0 Z",
    "eyeY": 29.6,
    "eyeDX": 5.8,
    "eyeW": 3.6,
    "eyeH": 5,
    "mouthY": 37,
    "mouthW": 6,
    "hl": [
      10.1,
      26.6,
      5,
      6.7
    ],
    "name": "raindrop",
    "cursor": {
      "style": "outline",
      "path": "M 0 0 C 4.47 0.89 12.74 1.56 16.98 5.81 A 7.9 7.9 0 0 1 5.81 16.98 C 1.56 12.74 0.89 4.47 0 0 Z",
      "eyes": [
        {
          "x": 9.38,
          "y": 12.51
        },
        {
          "x": 12.51,
          "y": 9.38
        }
      ],
      "eyeR": 1.19,
      "square": false,
      "stroke": 0.71
    }
  },
  "octagon": {
    "w": 40,
    "h": 40,
    "path": "M 40 24.28 Q 40 28.28 37.17 31.11 L 31.11 37.17 Q 28.28 40 24.28 40 L 15.72 40 Q 11.72 40 8.89 37.17 L 2.83 31.11 Q 0 28.28 -0 24.28 L -0 15.72 Q -0 11.72 2.83 8.89 L 8.89 2.83 Q 11.72 -0 15.72 -0 L 24.28 0 Q 28.28 0 31.11 2.83 L 37.17 8.89 Q 40 11.72 40 15.72 Z",
    "eyeY": 18.6,
    "eyeDX": 5,
    "eyeW": 3.6,
    "eyeH": 5,
    "mouthY": 26,
    "mouthW": 6.5,
    "hl": [
      14,
      12.4,
      3.8,
      5.9
    ],
    "name": "octagon",
    "cursor": {
      "style": "outline",
      "path": "M0 1.2 L0 16 L1 16.6 L3.9 14.1 L6.4 19.6 L7.6 20 L9.2 19.3 L9.6 18.2 L7.3 13.3 L11 13 L11.9 12.1 L11.5 11.1 L1.2 0.1 Z",
      "eyes": [
        {
          "x": 2.75,
          "y": 9.55
        },
        {
          "x": 5.45,
          "y": 11.25
        }
      ],
      "eyeR": 0.75,
      "square": true,
      "stroke": 0.7
    }
  },
  "dots": {
    "w": 58,
    "h": 58,
    "path": "M 16 29 A 13 13 0 0 1 42 29 A 13 13 0 0 1 16 29 Z",
    "eyeY": 27.4,
    "eyeDX": 3.6,
    "eyeW": 2.6,
    "eyeH": 3.6,
    "mouthY": 33.2,
    "mouthW": 4.5,
    "hl": [
      23.8,
      23.8,
      2.9,
      4.2
    ],
    "sats": [
      {
        "x": 29.0,
        "y": 6.25,
        "r": 3.58,
        "c": 1
      },
      {
        "x": 45.9,
        "y": 12.1,
        "r": 2.93,
        "c": 2
      },
      {
        "x": 51.75,
        "y": 29.0,
        "r": 3.9,
        "c": 1
      },
      {
        "x": 45.25,
        "y": 45.9,
        "r": 2.6,
        "c": 3
      },
      {
        "x": 29.0,
        "y": 51.75,
        "r": 3.58,
        "c": 2
      },
      {
        "x": 12.1,
        "y": 45.9,
        "r": 2.93,
        "c": 1
      },
      {
        "x": 6.25,
        "y": 29.0,
        "r": 3.9,
        "c": 3
      },
      {
        "x": 12.75,
        "y": 12.1,
        "r": 2.6,
        "c": 2
      },
      {
        "x": 38.1,
        "y": 3.0,
        "r": 1.62,
        "c": 1
      },
      {
        "x": 54.35,
        "y": 39.4,
        "r": 1.62,
        "c": 3
      },
      {
        "x": 3.65,
        "y": 19.25,
        "r": 1.62,
        "c": 2
      }
    ],
    "name": "dots",
    "cursor": {
      "style": "dots",
      "path": "M0 0 L0 17 L4 13.6 L6.9 20 L9.6 18.8 L6.8 12.6 L12 12.4 Z",
      "eyes": [
        {
          "x": 2.7,
          "y": 9.6
        },
        {
          "x": 5.4,
          "y": 11.3
        }
      ],
      "eyeR": 0.95,
      "square": false,
      "dots": [
        {
          "x": 0.0,
          "y": 0.0,
          "r": 1.3,
          "c": 1
        },
        {
          "x": 0.0,
          "y": 2.05,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 0.0,
          "y": 4.1,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 0.0,
          "y": 6.15,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 0.0,
          "y": 8.2,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 0.0,
          "y": 10.25,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 0.0,
          "y": 12.3,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 0.0,
          "y": 14.35,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 0.0,
          "y": 16.4,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 1.1,
          "y": 16.06,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 2.67,
          "y": 14.73,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 4.12,
          "y": 13.87,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 4.97,
          "y": 15.74,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 5.81,
          "y": 17.61,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 6.66,
          "y": 19.47,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 8.24,
          "y": 19.4,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 9.37,
          "y": 18.28,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 8.52,
          "y": 16.42,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 7.68,
          "y": 14.55,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 6.84,
          "y": 12.68,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 8.76,
          "y": 12.52,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 10.81,
          "y": 12.45,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 11.4,
          "y": 11.78,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 9.98,
          "y": 10.31,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 8.55,
          "y": 8.84,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 7.13,
          "y": 7.36,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 5.7,
          "y": 5.89,
          "r": 0.95,
          "c": 3
        },
        {
          "x": 4.28,
          "y": 4.42,
          "r": 0.95,
          "c": 1
        },
        {
          "x": 2.85,
          "y": 2.95,
          "r": 0.95,
          "c": 2
        },
        {
          "x": 1.43,
          "y": 1.47,
          "r": 0.95,
          "c": 3
        }
      ]
    }
  }
}

function palette(name) {
  return palettes.hasOwnProperty(name) ? palettes[name] : palettes[paletteNames[0]]
}

function character(name) {
  return characters.hasOwnProperty(name) ? characters[name] : characters[characterNames[0]]
}
