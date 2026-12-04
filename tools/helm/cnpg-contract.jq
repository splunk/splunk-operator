.artifacts as $artifacts
| [$artifacts[] | select(.id == "cloudnative-pg")][0] as $image
| [$artifacts[] | select(.id == "chart-cloudnative-pg")][0] as $chart
| [$image.sources[] | select(.kind == "source-archive")][0].ref
| ltrimstr("v")
| {builds: [{version: ., chartVersion: $chart.version, digest: $image.public.digest}]}
| select(.builds[0].chartVersion != null and (.builds[0].digest | test("^sha256:[0-9a-f]{64}$")))
