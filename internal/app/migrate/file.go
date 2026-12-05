package migrate

import (
	"strings"

	"golang.org/x/crypto/ssh"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/value"
)

func fileBinding(target config.Target, opts Options) (environment.TargetBinding, artifact.Artifact, []Loss) {
	var losses []Loss
	add := func(field, reason string) { losses = append(losses, Loss{Field: field, Reason: reason}) }
	if !targetRefPattern.MatchString(target.Ref) {
		add("spec.target.ref", "supply a stable file target identity")
	}
	binding := environment.TargetBinding{Driver: target.Kind, Config: map[string]value.Ref{"ref": value.Literal(target.Ref)}}
	switch target.Criticality {
	case "":
	case "low", "medium", "high", "critical":
		binding.Config["criticality"] = value.Literal(target.Criticality)
	default:
		add("spec.target.criticality", "supply a supported criticality band")
	}

	authKey := "password"
	options := []string{"host", "port", "user", "deployPath", "stampPath"}
	if target.Kind == "ssh" {
		authKey = "privateKeyPath"
		options = append(options, "hostKey", "healthCmd")
	}
	options = append(options, authKey)
	recognized := 0
	for _, key := range options {
		raw, present := target.Spec[key]
		if present {
			recognized++
		}
		field := "spec.target.spec." + key
		setting, isString := raw.(string)
		switch key {
		case authKey:
			name, ok := strings.CutPrefix(setting, "secret:")
			ref := value.Secret(name)
			if !ok || ref.Validate() != nil {
				add(field, "supply a secret:<name> reference for authentication")
				continue
			}
			binding.Config[key] = ref
		case "host":
			if strings.TrimSpace(setting) == "" || strings.HasPrefix(setting, "secret:") {
				add(field, "supply an explicit host")
				continue
			}
			binding.Config[key] = value.Literal(setting)
		case "hostKey":
			keyData, _, _, _, err := ssh.ParseAuthorizedKey([]byte(setting))
			if err != nil {
				add(field, "supply a pinned SSH host public key")
				continue
			}
			binding.Config[key] = value.Literal(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(keyData))))
		default:
			if !present {
				continue
			}
			if !isString || strings.HasPrefix(setting, "secret:") {
				add(field, "supply a literal string for this file target option")
				continue
			}
			binding.Config[key] = value.Literal(setting)
		}
	}
	if recognized != len(target.Spec) {
		add("spec.target.spec", "review additional options for this v1 file target")
	}
	if len(losses) == 0 {
		if _, err := deploy.FileTargetSpec(binding); err != nil {
			add("spec.target.spec", err.Error())
		}
	}

	path := strings.TrimPrefix(opts.FileArtifactPath, "./")
	var releaseFile artifact.Artifact
	switch {
	case opts.FileArtifactPath == "":
		add("artifact.file", "supply the reviewed deployment payload with --file-artifact")
	case opts.ConfigRoot == "":
		add("artifact.file", "supply the configuration directory for the reviewed deployment payload")
	default:
		payload, ok := readLocalArtifact(opts.ConfigRoot, path)
		if !ok {
			add("artifact.file", "use a regular payload file at a relative path inside the configuration directory")
		} else {
			releaseFile = artifact.Artifact{Kind: artifact.KindFile, Digest: digest.Of(payload), Locator: "file:" + path, Size: int64(len(payload))}
		}
	}
	return binding, releaseFile, losses
}
