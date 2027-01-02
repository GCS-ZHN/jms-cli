package update

// BuildChannel is "release" only in binaries produced by the signed release
// pipeline. Development and go-install builds leave it at the default and are
// never replaced by jms update.
var BuildChannel = "dev"

// IsReleaseBuild reports whether this binary came from the release pipeline.
func IsReleaseBuild() bool { return BuildChannel == "release" }
