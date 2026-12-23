# Docker and Station running across

Medians of 5 repetitions. The difference is Station relative to Docker with a 95% interval. "Equivalent" means below 3% or not distinguishable.

## Direct to the app container

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 3165 | 3197 | +2% (-0 to +4) | equivalent |
| static_page | 10 | 25251 | 25501 | +1% (-3 to +6) | equivalent |
| static_page | 25 | 29075 | 30568 | +4% (-2 to +9) | equivalent |
| static_page | 50 | 28393 | 31149 | +3% (-6 to +13) | unclear |
| static_page | 100 | 28676 | 30547 | +6% (+1 to +10) | Station |
| profile | 1 | 1412 | 1434 | +1% (-0 to +3) | equivalent |
| profile | 10 | 1725 | 2040 | +15% (+6 to +23) | Station |
| profile | 25 | 1371 | 1554 | +20% (+0 to +43) | Station |
| profile | 50 | 1360 | 1614 | +15% (+8 to +21) | Station |
| profile | 100 | 1244 | 1547 | +8% (-16 to +40) | unclear |
| profile | 200 | 1124 | 1280 | +21% (+4 to +42) | Station |
| send_message | 1 | 236.7 | 234.7 | -3% (-17 to +14) | unclear |
| send_message | 25 | 681.9 | 717.2 | +0% (-16 to +19) | unclear |
| send_message | 100 | 598.7 | 613.5 | +2% (-7 to +13) | unclear |
| health_db | 25 | 2129 | 2679 | +25% (+13 to +39) | Station |
| conversations | 25 | 333.8 | 351.2 | +6% (-8 to +23) | unclear |
| messages | 25 | 1192 | 1118 | +8% (-6 to +24) | unclear |
| script_40k | 25 | 32930 | 33137 | +1% (-6 to +10) | unclear |
| download_35m | 4 | 251.1 | 236.2 | +4% (-16 to +28) | unclear |
| login | 4 | 65.00 | 65.16 | +2% (-3 to +7) | equivalent |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.311 | 0.307 | -2% (-3 to +0) | equivalent |
| static_page | 10 | 0.341 | 0.336 | -2% (-6 to +2) | equivalent |
| static_page | 25 | 0.697 | 0.672 | -3% (-6 to -0) | Station |
| static_page | 50 | 1.33 | 1.24 | -2% (-9 to +7) | unclear |
| static_page | 100 | 2.53 | 2.40 | -4% (-7 to +0) | equivalent |
| profile | 1 | 0.705 | 0.692 | -1% (-2 to +1) | equivalent |
| profile | 10 | 2.48 | 2.02 | -18% (-31 to -2) | Station |
| profile | 25 | 6.79 | 5.05 | -32% (-55 to +3) | unclear |
| profile | 50 | 8.81 | 5.33 | -37% (-51 to -19) | Station |
| profile | 100 | 9.87 | 5.56 | -23% (-59 to +46) | unclear |
| profile | 200 | 11.42 | 7.92 | -39% (-67 to +13) | unclear |
| send_message | 1 | 4.21 | 4.23 | +2% (-7 to +12) | unclear |
| send_message | 25 | 26.46 | 24.79 | -2% (-15 to +13) | unclear |
| send_message | 100 | 70.81 | 60.27 | -14% (-45 to +33) | unclear |
| health_db | 25 | 2.70 | 1.63 | -43% (-55 to -27) | Station |
| conversations | 25 | 59.61 | 55.00 | -8% (-19 to +5) | unclear |
| messages | 25 | 9.06 | 9.33 | -13% (-34 to +14) | unclear |
| script_40k | 25 | 0.610 | 0.617 | -3% (-9 to +4) | unclear |
| download_35m | 4 | 16.03 | 16.84 | -3% (-25 to +26) | unclear |
| login | 4 | 58.51 | 58.16 | -0% (-3 to +2) | equivalent |
| profile_500rps | 25 | 1.41 | 1.35 | -20% (-58 to +51) | unclear |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.416 | 0.416 | -3% (-8 to +3) | equivalent |
| static_page | 10 | 1.29 | 1.28 | +1% (-8 to +10) | unclear |
| static_page | 25 | 3.23 | 2.95 | -4% (-17 to +11) | unclear |
| static_page | 50 | 7.41 | 6.49 | -6% (-17 to +7) | unclear |
| static_page | 100 | 14.74 | 13.18 | -8% (-12 to -4) | Station |
| profile | 1 | 0.888 | 0.846 | -5% (-15 to +5) | unclear |
| profile | 10 | 28.70 | 23.86 | -11% (-17 to -4) | Station |
| profile | 25 | 83.42 | 77.80 | -9% (-23 to +8) | unclear |
| profile | 50 | 168.3 | 161.2 | -8% (-22 to +9) | unclear |
| profile | 100 | 374.6 | 345.5 | -5% (-22 to +15) | unclear |
| profile | 200 | 814.8 | 590.2 | -12% (-34 to +17) | unclear |
| send_message | 1 | 7.47 | 5.32 | -6% (-46 to +64) | unclear |
| send_message | 25 | 96.01 | 103.3 | +9% (-16 to +42) | unclear |
| send_message | 100 | 511.4 | 550.1 | +3% (-5 to +13) | unclear |
| health_db | 25 | 63.44 | 57.35 | -10% (-12 to -7) | Station |
| conversations | 25 | 163.1 | 184.1 | +5% (-13 to +27) | unclear |
| messages | 25 | 91.21 | 91.63 | +1% (-8 to +10) | unclear |
| script_40k | 25 | 2.99 | 2.71 | -4% (-16 to +11) | unclear |
| download_35m | 4 | 26.57 | 25.25 | -9% (-33 to +23) | unclear |
| login | 4 | 75.94 | 69.30 | -4% (-25 to +21) | unclear |
| profile_500rps | 25 | 2.14 | 2.01 | -6% (-19 to +8) | unclear |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 306.5 | 303.9 | -2% (-6 to +2) | equivalent |
| static_page | 10 | 127.9 | 125.2 | -2% (-7 to +3) | equivalent |
| static_page | 25 | 125.6 | 121.3 | -3% (-7 to +0) | equivalent |
| static_page | 50 | 131.6 | 121.6 | -2% (-10 to +7) | unclear |
| static_page | 100 | 134.9 | 126.8 | -5% (-9 to -1) | Station |
| profile | 1 | 814.6 | 808.8 | -2% (-4 to +1) | equivalent |
| profile | 10 | 2269 | 1871 | -13% (-21 to -4) | Station |
| profile | 25 | 2865 | 2515 | -16% (-28 to -1) | Station |
| profile | 50 | 2893 | 2427 | -13% (-19 to -8) | Station |
| profile | 100 | 3176 | 2552 | -8% (-29 to +19) | unclear |
| profile | 200 | 3525 | 3078 | -18% (-31 to -3) | Station |
| send_message | 1 | 3788 | 3696 | +0% (-9 to +10) | unclear |
| send_message | 25 | 5736 | 5273 | +0% (-17 to +21) | unclear |
| send_message | 100 | 6612 | 6397 | -3% (-13 to +7) | unclear |
| health_db | 25 | 1825 | 1466 | -20% (-28 to -11) | Station |
| conversations | 25 | 11594 | 11247 | -4% (-16 to +10) | unclear |
| messages | 25 | 3252 | 3546 | -8% (-21 to +7) | unclear |
| script_40k | 25 | 110.2 | 111.4 | -2% (-8 to +6) | equivalent |
| download_35m | 4 | 6127 | 5599 | -4% (-17 to +10) | unclear |
| login | 4 | 58156 | 57966 | -1% (-6 to +3) | equivalent |
| profile_500rps | 25 | 913.3 | 898.5 | -5% (-19 to +11) | unclear |

## Full route, session mode: Caddy, edge proxy, relayd, app

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 334.4 | 494.5 | +48% (+41 to +55) | Station |
| static_page | 10 | 1021 | 1610 | +57% (+39 to +76) | Station |
| static_page | 25 | 1064 | 1660 | +50% (+29 to +74) | Station |
| static_page | 50 | 1128 | 1894 | +35% (-21 to +131) | unclear |
| static_page | 100 | 1125 | 1872 | +97% (+28 to +203) | Station |
| profile | 1 | 295.5 | 409.3 | +45% (+31 to +61) | Station |
| profile | 10 | 537.7 | 643.8 | +21% (+18 to +25) | Station |
| profile | 25 | 472.4 | 578.9 | +36% (+5 to +75) | Station |
| profile | 50 | 446.0 | 558.4 | +19% (-1 to +42) | unclear |
| profile | 100 | 411.8 | 516.5 | +26% (+10 to +44) | Station |
| profile | 200 | 350.2 | 439.8 | +33% (-12 to +101) | unclear |
| send_message | 1 | 136.0 | 156.9 | +24% (+10 to +38) | Station |
| send_message | 25 | 294.1 | 339.3 | +32% (-7 to +86) | unclear |
| send_message | 100 | 268.4 | 313.0 | +34% (-13 to +106) | unclear |
| health_db | 25 | 704.9 | 814.5 | +16% (+3 to +31) | Station |
| conversations | 25 | 184.7 | 196.1 | +9% (+4 to +14) | Station |
| messages | 25 | 377.9 | 471.2 | +26% (+16 to +38) | Station |
| script_40k | 25 | 1036 | 1700 | +80% (+39 to +133) | Station |
| download_35m | 4 | 13.19 | 26.50 | +119% (+59 to +204) | Station |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 2.88 | 1.97 | -33% (-40 to -26) | Station |
| static_page | 10 | 9.38 | 5.89 | -35% (-42 to -27) | Station |
| static_page | 25 | 22.23 | 14.75 | -31% (-42 to -18) | Station |
| static_page | 50 | 42.48 | 26.17 | -21% (-59 to +53) | unclear |
| static_page | 100 | 84.47 | 52.21 | -47% (-63 to -24) | Station |
| profile | 1 | 3.24 | 2.38 | -27% (-34 to -20) | Station |
| profile | 10 | 13.62 | 10.47 | -24% (-27 to -22) | Station |
| profile | 25 | 37.20 | 28.97 | -32% (-48 to -11) | Station |
| profile | 50 | 73.30 | 50.86 | -30% (-44 to -14) | Station |
| profile | 100 | 115.8 | 75.66 | -36% (-42 to -28) | Station |
| profile | 200 | 145.7 | 84.80 | -64% (-77 to -43) | Station |
| send_message | 1 | 7.06 | 6.22 | -16% (-22 to -9) | Station |
| send_message | 25 | 81.03 | 65.58 | -28% (-43 to -8) | Station |
| send_message | 100 | 312.8 | 232.8 | -31% (-50 to -3) | Station |
| health_db | 25 | 27.88 | 22.31 | -20% (-30 to -8) | Station |
| conversations | 25 | 127.5 | 121.4 | -9% (-16 to -1) | Station |
| messages | 25 | 54.14 | 35.98 | -32% (-38 to -26) | Station |
| script_40k | 25 | 22.65 | 14.21 | -43% (-55 to -27) | Station |
| download_35m | 4 | 264.2 | 143.5 | -48% (-61 to -31) | Station |
| login_paced | 1 | 61.23 | 58.86 | -5% (-7 to -3) | Station |
| profile_500rps | 25 | 3.89 | 2.88 | -65% (-96 to +208) | unclear |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 3.95 | 2.74 | -38% (-59 to -4) | Station |
| static_page | 10 | 25.35 | 13.55 | -47% (-54 to -39) | Station |
| static_page | 25 | 48.65 | 28.62 | -36% (-45 to -26) | Station |
| static_page | 50 | 67.38 | 43.21 | -30% (-44 to -12) | Station |
| static_page | 100 | 115.9 | 79.66 | -42% (-56 to -24) | Station |
| profile | 1 | 4.76 | 4.02 | -36% (-63 to +12) | unclear |
| profile | 10 | 49.12 | 44.09 | -9% (-11 to -7) | Station |
| profile | 25 | 135.6 | 117.1 | -21% (-38 to +1) | unclear |
| profile | 50 | 290.1 | 256.7 | -4% (-29 to +31) | unclear |
| profile | 100 | 735.5 | 624.2 | -19% (-39 to +7) | unclear |
| profile | 200 | 1416 | 926.3 | -26% (-55 to +24) | unclear |
| send_message | 1 | 10.47 | 8.98 | -32% (-64 to +28) | unclear |
| send_message | 25 | 163.3 | 146.9 | -27% (-60 to +31) | unclear |
| send_message | 100 | 726.4 | 686.7 | -15% (-32 to +5) | unclear |
| health_db | 25 | 97.95 | 87.32 | -12% (-21 to -2) | Station |
| conversations | 25 | 235.1 | 210.0 | -9% (-16 to -3) | Station |
| messages | 25 | 154.9 | 136.3 | -14% (-20 to -8) | Station |
| script_40k | 25 | 49.64 | 28.50 | -47% (-59 to -32) | Station |
| download_35m | 4 | 599.2 | 199.0 | -68% (-82 to -44) | Station |
| login_paced | 1 | 79.52 | 60.74 | -21% (-24 to -18) | Station |
| profile_500rps | 25 | 35.79 | 4.18 | -89% (-94 to -80) | Station |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 5008 | 3084 | -38% (-41 to -35) | Station |
| static_page | 10 | 3583 | 2080 | -37% (-44 to -30) | Station |
| static_page | 25 | 3300 | 2185 | -33% (-43 to -22) | Station |
| static_page | 50 | 3214 | 1940 | -26% (-56 to +24) | unclear |
| static_page | 100 | 3201 | 1927 | -49% (-67 to -20) | Station |
| profile | 1 | 5313 | 3439 | -39% (-45 to -31) | Station |
| profile | 10 | 7067 | 5851 | -17% (-20 to -15) | Station |
| profile | 25 | 8323 | 6666 | -26% (-43 to -6) | Station |
| profile | 50 | 8766 | 7072 | -16% (-30 to +0) | unclear |
| profile | 100 | 9582 | 7570 | -21% (-31 to -9) | Station |
| profile | 200 | 11175 | 8822 | -25% (-50 to +13) | unclear |
| send_message | 1 | 8692 | 6980 | -26% (-34 to -16) | Station |
| send_message | 25 | 13251 | 11254 | -24% (-46 to +7) | unclear |
| send_message | 100 | 14691 | 12519 | -25% (-51 to +14) | unclear |
| health_db | 25 | 5519 | 4745 | -13% (-24 to -2) | Station |
| conversations | 25 | 21117 | 19557 | -8% (-12 to -4) | Station |
| messages | 25 | 10280 | 8188 | -21% (-28 to -14) | Station |
| script_40k | 25 | 3467 | 2076 | -45% (-58 to -29) | Station |
| download_35m | 4 | 281285 | 142557 | -50% (-54 to -46) | Station |
| login_paced | 1 | 86776 | 67038 | -22% (-26 to -17) | Station |
| profile_500rps | 25 | 4716 | 3236 | -37% (-53 to -17) | Station |

## Edge proxy to app, edge mode, no relayd

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1520 | 1608 | +6% (+4 to +8) | Station |
| static_page | 10 | 4702 | 6562 | +40% (+23 to +59) | Station |
| static_page | 25 | 5285 | 1912 | -60% (-72 to -43) | Docker |
| static_page | 50 | 5537 | 1707 | -68% (-70 to -66) | Docker |
| static_page | 100 | 5655 | 1578 | -73% (-75 to -70) | Docker |
| profile | 1 | 931.7 | 984.3 | +7% (+2 to +12) | Station |
| profile | 10 | 890.3 | 1221 | +32% (+21 to +45) | Station |
| profile | 25 | 784.9 | 1051 | +33% (+24 to +42) | Station |
| profile | 50 | 719.1 | 970.8 | +33% (+24 to +44) | Station |
| profile | 100 | 700.9 | 928.1 | +30% (+21 to +40) | Station |
| profile | 200 | 633.4 | 828.3 | +27% (+14 to +43) | Station |
| send_message | 1 | 217.3 | 208.3 | -2% (-10 to +5) | unclear |
| send_message | 25 | 482.6 | 540.7 | +10% (+5 to +16) | Station |
| send_message | 100 | 411.6 | 458.5 | +18% (+5 to +32) | Station |
| health_db | 25 | 1091 | 1538 | +44% (+35 to +54) | Station |
| conversations | 25 | 249.9 | 283.1 | +15% (+4 to +28) | Station |
| messages | 25 | 592.5 | 718.7 | +29% (+8 to +54) | Station |
| script_40k | 25 | 3757 | 7192 | +73% (+51 to +99) | Station |
| download_35m | 4 | 10.27 | 74.23 | +1022% (+386 to +2492) | Station |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.643 | 0.611 | -6% (-7 to -4) | Station |
| static_page | 10 | 1.97 | 1.17 | -39% (-42 to -36) | Station |
| static_page | 25 | 4.33 | 11.33 | +117% (+22 to +288) | Docker |
| static_page | 50 | 8.35 | 24.36 | +186% (+175 to +197) | Docker |
| static_page | 100 | 16.45 | 54.70 | +252% (+207 to +302) | Docker |
| profile | 1 | 1.04 | 0.993 | -5% (-9 to -2) | Station |
| profile | 10 | 5.64 | 3.80 | -30% (-36 to -23) | Station |
| profile | 25 | 14.12 | 9.55 | -32% (-38 to -25) | Station |
| profile | 50 | 24.40 | 16.09 | -35% (-44 to -25) | Station |
| profile | 100 | 29.38 | 17.78 | -38% (-42 to -33) | Station |
| profile | 200 | 33.53 | 16.76 | -44% (-61 to -22) | Station |
| send_message | 1 | 4.57 | 4.57 | +2% (-4 to +7) | equivalent |
| send_message | 25 | 39.23 | 35.24 | -13% (-21 to -4) | Station |
| send_message | 100 | 148.4 | 105.5 | -31% (-46 to -12) | Station |
| health_db | 25 | 10.11 | 5.66 | -46% (-52 to -40) | Station |
| conversations | 25 | 86.70 | 74.13 | -15% (-23 to -6) | Station |
| messages | 25 | 25.18 | 17.81 | -32% (-43 to -19) | Station |
| script_40k | 25 | 6.22 | 3.14 | -45% (-51 to -39) | Station |
| download_35m | 4 | 189.1 | 50.83 | -85% (-95 to -52) | Station |
| profile_500rps | 25 | 1.64 | 1.63 | -0% (-4 to +3) | equivalent |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.906 | 0.955 | +10% (+1 to +19) | Docker |
| static_page | 10 | 5.83 | 7.22 | +17% (-14 to +59) | unclear |
| static_page | 25 | 12.91 | 41.76 | +222% (+193 to +252) | Docker |
| static_page | 50 | 22.74 | 95.96 | +302% (+255 to +355) | Docker |
| static_page | 100 | 40.06 | 180.3 | +353% (+307 to +404) | Docker |
| profile | 1 | 1.72 | 1.50 | -9% (-24 to +8) | unclear |
| profile | 10 | 40.83 | 32.79 | -17% (-26 to -7) | Station |
| profile | 25 | 105.6 | 91.55 | -13% (-21 to -4) | Station |
| profile | 50 | 223.4 | 187.0 | -12% (-23 to +1) | unclear |
| profile | 100 | 399.6 | 404.4 | -7% (-21 to +9) | unclear |
| profile | 200 | 791.3 | 738.4 | -13% (-26 to +2) | unclear |
| send_message | 1 | 5.65 | 7.12 | +11% (-17 to +49) | unclear |
| send_message | 25 | 118.9 | 114.6 | +4% (-13 to +24) | unclear |
| send_message | 100 | 567.9 | 575.9 | -0% (-9 to +10) | unclear |
| health_db | 25 | 81.17 | 68.94 | -15% (-18 to -12) | Station |
| conversations | 25 | 187.7 | 167.5 | -11% (-23 to +1) | unclear |
| messages | 25 | 127.0 | 115.0 | -12% (-27 to +6) | unclear |
| script_40k | 25 | 15.86 | 10.28 | -29% (-44 to -12) | Station |
| download_35m | 4 | 553.2 | 86.25 | -89% (-93 to -81) | Station |
| profile_500rps | 25 | 2.43 | 2.44 | +0% (-6 to +8) | equivalent |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1322 | 899.0 | -33% (-34 to -31) | Station |
| static_page | 10 | 784.2 | 530.0 | -30% (-40 to -19) | Station |
| static_page | 25 | 715.2 | 2033 | +155% (+79 to +262) | Docker |
| static_page | 50 | 701.6 | 2272 | +214% (+193 to +236) | Docker |
| static_page | 100 | 692.9 | 2478 | +272% (+234 to +314) | Docker |
| profile | 1 | 1910 | 1376 | -29% (-34 to -24) | Station |
| profile | 10 | 4269 | 3128 | -24% (-30 to -18) | Station |
| profile | 25 | 5033 | 3721 | -25% (-30 to -19) | Station |
| profile | 50 | 5498 | 4073 | -25% (-31 to -19) | Station |
| profile | 100 | 5640 | 4257 | -23% (-28 to -18) | Station |
| profile | 200 | 6255 | 4756 | -22% (-30 to -12) | Station |
| send_message | 1 | 5033 | 4492 | -10% (-15 to -5) | Station |
| send_message | 25 | 8056 | 7167 | -9% (-12 to -7) | Station |
| send_message | 100 | 9612 | 8617 | -15% (-25 to -5) | Station |
| health_db | 25 | 3608 | 2561 | -31% (-35 to -26) | Station |
| conversations | 25 | 15592 | 13805 | -13% (-22 to -4) | Station |
| messages | 25 | 6622 | 5288 | -24% (-36 to -9) | Station |
| script_40k | 25 | 1030 | 511.8 | -45% (-52 to -38) | Station |
| download_35m | 4 | 208143 | 48231 | -80% (-87 to -71) | Station |
| profile_500rps | 25 | 2060 | 1508 | -27% (-31 to -22) | Station |

## Full route, edge mode: Caddy, edge proxy, app

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 944.7 | 973.5 | +6% (-1 to +13) | unclear |
| static_page | 10 | 2983 | 3319 | +11% (-6 to +32) | unclear |
| static_page | 25 | 3460 | 1420 | -56% (-65 to -44) | Docker |
| static_page | 50 | 3559 | 1425 | -58% (-60 to -56) | Docker |
| static_page | 100 | 3519 | 1228 | -62% (-68 to -55) | Docker |
| profile | 1 | 663.7 | 690.6 | +13% (-9 to +39) | unclear |
| profile | 10 | 723.6 | 879.4 | +22% (+14 to +31) | Station |
| profile | 25 | 653.0 | 789.9 | +22% (+19 to +26) | Station |
| profile | 50 | 588.7 | 755.6 | +27% (+20 to +33) | Station |
| profile | 100 | 566.9 | 679.1 | +17% (+8 to +27) | Station |
| profile | 200 | 502.2 | 625.9 | +25% (+19 to +31) | Station |
| send_message | 1 | 185.3 | 187.7 | -2% (-7 to +4) | equivalent |
| send_message | 25 | 384.6 | 432.9 | +9% (+2 to +16) | Station |
| send_message | 100 | 330.2 | 374.5 | +19% (+12 to +27) | Station |
| health_db | 25 | 899.1 | 1139 | +33% (+18 to +49) | Station |
| conversations | 25 | 217.3 | 215.4 | -1% (-14 to +14) | unclear |
| messages | 25 | 506.3 | 556.8 | +10% (+5 to +16) | Station |
| script_40k | 25 | 2557 | 3732 | +41% (+33 to +49) | Station |
| download_35m | 4 | 16.02 | 34.97 | +146% (+98 to +208) | Station |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1.03 | 0.995 | -5% (-9 to -2) | Station |
| static_page | 10 | 3.09 | 2.44 | -21% (-26 to -15) | Station |
| static_page | 25 | 6.73 | 16.85 | +111% (+38 to +222) | Docker |
| static_page | 50 | 12.76 | 30.31 | +125% (+112 to +139) | Docker |
| static_page | 100 | 25.89 | 70.72 | +152% (+103 to +213) | Docker |
| profile | 1 | 1.47 | 1.40 | -12% (-29 to +9) | unclear |
| profile | 10 | 7.70 | 6.06 | -23% (-30 to -15) | Station |
| profile | 25 | 19.31 | 16.25 | -25% (-38 to -11) | Station |
| profile | 50 | 43.13 | 25.52 | -39% (-52 to -24) | Station |
| profile | 100 | 45.04 | 36.54 | -39% (-71 to +30) | unclear |
| profile | 200 | 73.29 | 31.75 | -70% (-87 to -27) | Station |
| send_message | 1 | 5.26 | 5.15 | +2% (-3 to +7) | equivalent |
| send_message | 25 | 54.25 | 45.72 | -13% (-22 to -3) | Station |
| send_message | 100 | 252.1 | 160.9 | -36% (-48 to -22) | Station |
| health_db | 25 | 16.75 | 10.60 | -37% (-53 to -17) | Station |
| conversations | 25 | 103.0 | 104.0 | -1% (-13 to +12) | unclear |
| messages | 25 | 37.15 | 27.41 | -25% (-36 to -13) | Station |
| script_40k | 25 | 9.03 | 6.25 | -28% (-33 to -23) | Station |
| download_35m | 4 | 184.1 | 107.7 | -39% (-46 to -31) | Station |
| profile_500rps | 25 | 2.08 | 2.04 | -1% (-5 to +3) | equivalent |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1.68 | 1.68 | +5% (-19 to +38) | unclear |
| static_page | 10 | 8.29 | 11.44 | +25% (-20 to +93) | unclear |
| static_page | 25 | 18.19 | 48.60 | +160% (+140 to +182) | Docker |
| static_page | 50 | 35.26 | 108.2 | +190% (+151 to +234) | Docker |
| static_page | 100 | 71.05 | 212.7 | +203% (+178 to +231) | Docker |
| profile | 1 | 2.27 | 2.40 | -3% (-25 to +25) | unclear |
| profile | 10 | 39.68 | 37.64 | -8% (-18 to +3) | unclear |
| profile | 25 | 115.8 | 97.50 | -11% (-19 to -2) | Station |
| profile | 50 | 260.8 | 234.6 | -7% (-14 to +0) | unclear |
| profile | 100 | 498.1 | 480.6 | -5% (-34 to +38) | unclear |
| profile | 200 | 855.2 | 727.5 | -8% (-31 to +23) | unclear |
| send_message | 1 | 7.07 | 6.67 | -1% (-26 to +32) | unclear |
| send_message | 25 | 138.6 | 133.7 | -5% (-16 to +6) | unclear |
| send_message | 100 | 628.3 | 606.7 | -9% (-22 to +6) | unclear |
| health_db | 25 | 85.87 | 77.08 | -11% (-21 to -1) | Station |
| conversations | 25 | 200.4 | 213.7 | +3% (-15 to +24) | unclear |
| messages | 25 | 124.4 | 124.5 | +0% (-7 to +8) | equivalent |
| script_40k | 25 | 24.30 | 16.07 | -32% (-37 to -26) | Station |
| download_35m | 4 | 404.7 | 158.0 | -64% (-68 to -60) | Station |
| profile_500rps | 25 | 2.89 | 3.12 | +4% (-6 to +15) | unclear |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 2026 | 1544 | -26% (-32 to -19) | Station |
| static_page | 10 | 1188 | 1088 | -12% (-26 to +6) | unclear |
| static_page | 25 | 1111 | 2700 | +129% (+79 to +193) | Docker |
| static_page | 50 | 1072 | 2699 | +142% (+131 to +154) | Docker |
| static_page | 100 | 1110 | 3186 | +167% (+129 to +211) | Docker |
| profile | 1 | 2588 | 2000 | -28% (-41 to -13) | Station |
| profile | 10 | 5274 | 4278 | -18% (-24 to -12) | Station |
| profile | 25 | 6039 | 4894 | -18% (-20 to -16) | Station |
| profile | 50 | 6688 | 5212 | -21% (-25 to -17) | Station |
| profile | 100 | 7001 | 5795 | -15% (-22 to -8) | Station |
| profile | 200 | 7857 | 6324 | -20% (-23 to -16) | Station |
| send_message | 1 | 5989 | 5500 | -9% (-14 to -3) | Station |
| send_message | 25 | 10001 | 8848 | -8% (-14 to -2) | Station |
| send_message | 100 | 11932 | 10470 | -16% (-21 to -11) | Station |
| health_db | 25 | 4381 | 3390 | -25% (-33 to -16) | Station |
| conversations | 25 | 17868 | 18141 | +0% (-11 to +13) | unclear |
| messages | 25 | 7785 | 7057 | -9% (-14 to -5) | Station |
| script_40k | 25 | 1483 | 994.0 | -31% (-35 to -27) | Station |
| download_35m | 4 | 241129 | 108855 | -59% (-66 to -50) | Station |
| profile_500rps | 25 | 2639 | 2121 | -20% (-23 to -17) | Station |

## WebSocket and signalling

| Measurement | Route | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| WebSocket upgrade P50, ms | session direct | 0.728 | 0.638 | +5% (-26 to +49) | unclear |
| Message round trip P50, ms | session direct | 0.640 | 0.647 | +1% (-7 to +10) | unclear |
| Message round trip P99, ms | session direct | 0.944 | 0.964 | +5% (-19 to +35) | unclear |
| Ping round trip P50, ms | session direct | 0.223 | 0.225 | +1% (-5 to +8) | equivalent |
| Invite to ring P50, ms | session direct | 3.31 | 3.16 | +0% (-14 to +17) | unclear |
| Invite to answer and ICE P50, ms | session direct | 8.48 | 8.10 | +7% (-19 to +41) | unclear |
| Invite to connected WebRTC peers P50, ms | session direct | 8.60 | 8.55 | -3% (-14 to +10) | unclear |
| WebSocket upgrade P50, ms | session full | 21.98 | 14.12 | -37% (-53 to -15) | Station |
| Message round trip P50, ms | session full | 2.08 | 1.86 | -11% (-14 to -9) | Station |
| Message round trip P99, ms | session full | 2.77 | 2.47 | -7% (-19 to +6) | unclear |
| Ping round trip P50, ms | session full | 0.811 | 0.692 | -15% (-16 to -14) | Station |
| Invite to ring P50, ms | session full | 3.98 | 3.79 | -8% (-20 to +6) | unclear |
| Invite to answer and ICE P50, ms | session full | 11.24 | 10.34 | -10% (-16 to -3) | Station |
| Invite to connected WebRTC peers P50, ms | session full | 11.00 | 10.50 | -6% (-13 to +1) | unclear |
| WebSocket upgrade P50, ms | edge edge | 1.76 | 1.94 | +22% (-3 to +55) | unclear |
| Message round trip P50, ms | edge edge | 0.984 | 1.03 | +4% (-1 to +10) | unclear |
| Message round trip P99, ms | edge edge | 1.47 | 1.43 | +4% (-8 to +17) | unclear |
| Ping round trip P50, ms | edge edge | 0.345 | 0.378 | +10% (+5 to +14) | Docker |
| Invite to ring P50, ms | edge edge | 3.37 | 3.40 | +4% (-4 to +13) | unclear |
| Invite to answer and ICE P50, ms | edge edge | 9.02 | 8.90 | +3% (-10 to +17) | unclear |
| Invite to connected WebRTC peers P50, ms | edge edge | 8.91 | 9.08 | +2% (-2 to +6) | equivalent |
| WebSocket upgrade P50, ms | edge full | 8.77 | 7.67 | -5% (-25 to +22) | unclear |
| Message round trip P50, ms | edge full | 1.40 | 1.50 | +8% (+2 to +14) | Docker |
| Message round trip P99, ms | edge full | 1.79 | 2.36 | +20% (-2 to +47) | unclear |
| Ping round trip P50, ms | edge full | 0.507 | 0.555 | +9% (+6 to +11) | Docker |
| Invite to ring P50, ms | edge full | 3.42 | 3.63 | +3% (+0 to +6) | Docker |
| Invite to answer and ICE P50, ms | edge full | 9.13 | 9.50 | +3% (-5 to +12) | unclear |
| Invite to connected WebRTC peers P50, ms | edge full | 9.67 | 9.79 | +1% (-3 to +5) | equivalent |

## Idle sockets

| Sockets | Route | Open Docker | Open Station | Engine and relayd KB per socket, Docker | Station | Connects/s Docker | Station |
|---|---:|---:|---:|---:|---:|---:|---|
| 100 | session direct | 100.0 | 100.0 | 0.000 | 0.000 | 751.2 | 922.7 |
| 500 | session direct | 500.0 | 500.0 | 0.000 | 0.000 | 1040 | 1133 |
| 1000 | session direct | 1000 | 1000 | 0.000 | 0.000 | 1156 | 1239 |
| 2000 | session direct | 2000 | 2000 | -0.210 | 0.000 | 1163 | 1319 |
| 100 | session edge | 100.0 | 100.0 | 41.57 | 19.25 | 572.8 | 587.8 |
| 500 | session edge | 500.0 | 500.0 | 82.29 | 71.64 | 586.7 | 564.0 |
| 1000 | session edge | 1000 | 1000 | 89.19 | 68.31 | 563.6 | 635.8 |
| 2000 | session edge | 1993 | 2000 | 93.18 | 37.11 | 525.2 | 602.4 |
| 100 | edge direct | 100.0 | 100.0 | 0.000 | 0.000 | 830.0 | 913.1 |
| 500 | edge direct | 500.0 | 500.0 | 0.000 | 0.000 | 1134 | 1079 |
| 1000 | edge direct | 1000 | 1000 | 0.010 | 0.000 | 1112 | 1122 |
| 2000 | edge direct | 2000 | 2000 | -0.154 | 0.000 | 1114 | 1178 |
| 100 | edge edge | 100.0 | 100.0 | 24.27 | 7.17 | 744.4 | 717.9 |
| 500 | edge edge | 500.0 | 500.0 | 24.60 | 31.29 | 839.4 | 773.5 |
| 1000 | edge edge | 1000 | 1000 | 24.69 | 30.19 | 915.0 | 848.7 |
| 2000 | edge edge | 1994 | 2000 | 24.85 | 43.76 | 910.9 | 865.7 |

## Idle

| Component | Docker MB | Station MB | Docker CPU % | Station CPU % |
|---|---:|---:|---:|---|
| app | 14.00 | 14.52 | 0.03 | 0.02 |
| database | 99.34 | 99.88 | 0.03 | 0.03 |
| edge_proxy | 9.57 | 14.14 | 0.00 | 0.00 |
| engine_daemon | 133.75 | 11.54 | 0.60 | 0.00 |
| port_proxy | 11.12 | 0.00 | 0.00 | 0.00 |
| relayd | 61.77 | 61.77 | 0.70 | 0.70 |
| caddy | 48.58 | 48.58 | 0.00 | 0.00 |

## Restart and deploy through relayd

| Operation | Docker ms | Station ms | Station vs Docker | Better |
|---|---:|---:|---:|---|
| restart | 1062 | 344.0 | -66% (-74 to -56) | Station |
| stop_start | 1467 | 484.3 | -68% (-72 to -63) | Station |
| redeploy | 7282 | 1934 | -72% (-80 to -62) | Station |
| rebuild | 39080 | 66312 | +68% (+50 to +89) | Docker |

| Requests failed during it, all repetitions | Docker | Station |
|---|---:|---|
| restart | 0 of 4000 | 0 of 4000 |
| stop_start | 1338 of 4000 | 266 of 4000 |
| redeploy | 0 of 4000 | 0 of 4000 |
| rebuild | 0 of 45000 | 0 of 45000 |

## Errors

| Engine | Requests | Failed | Scenario failures |
|---|---:|---:|---|
| docker | 2216627 | 711 | 0 |
| station | 2247887 | 1789 | 0 |

Spread of requests/s between repetitions (coefficient of variation): median 9.9%, worst 53.6%.

Both engines: binary identical, database version identical, database settings identical, rows identical, memory max identical, cpu max identical, pids max identical, cpus identical, seccomp identical, storage identical.
