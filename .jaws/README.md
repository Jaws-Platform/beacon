# Beacon image publishing

[jaws.hcl](jaws.hcl) requests the image repositories and the publish job. The JAWS product owner reviews grants separately. Validate from the repository root with a trusted owner checkout and a compatible Core release.

```sh
jaws core validate --platform "$OWNER/.jaws/platform.hcl" --project .jaws/jaws.hcl
```

Use the owner's actual entry path if it still lives at the repository root. Keep this declaration out of image build outputs. Release workflows stay in [.github/workflows](../.github/workflows/).
