package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func newEvalHoldoutCmd(env Env, gf *globalFlags) *cobra.Command {
	group := &cobra.Command{Use: "holdout", Short: "Manage an eval's private holdout"}
	group.AddCommand(
		&cobra.Command{
			Use: "set <eval-id> <manifest-path>", Short: "Attach a private holdout manifest", Args: cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				id, err := evalUUID(args[0], "eval")
				if err != nil {
					return err
				}
				manifest, err := readRegularFile(args[1], "holdout manifest", evalholdout.MaxBundleBytes)
				if err != nil {
					return err
				}
				raw := json.RawMessage(manifest)
				if !json.Valid(raw) {
					return uzicli.Exitf(uzicli.ExitUsage, "holdout manifest must be valid JSON")
				}
				_, err = evalHTTP(cmd.Context(), env, gf, http.MethodPut, evalPath+"/"+id+"/holdout", raw, false, true)
				return err
			},
		},
		&cobra.Command{
			Use: "verify <eval-id>", Short: "Request holdout verification on the eval's base", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				id, err := evalUUID(args[0], "eval")
				if err != nil {
					return err
				}
				return verifyEvalHoldout(cmd, env, gf, evalPath+"/"+id+"/holdout")
			},
		},
	)
	return group
}

func verifyEvalHoldout(cmd *cobra.Command, env Env, gf *globalFlags, path string) error {
	body, err := evalHTTP(cmd.Context(), env, gf, http.MethodPost, path+"/verify", nil, false, true)
	if err != nil {
		return err
	}
	// The API can accept the verification request with an empty response.
	if len(bytes.TrimSpace(body)) == 0 {
		body, err = evalHTTP(cmd.Context(), env, gf, http.MethodGet, path, nil, false, true)
		if err != nil {
			return err
		}
	}

	// Print only the public holdout metadata fields.
	var out struct {
		Version      int32  `json:"version"`
		Revision     int32  `json:"revision"`
		BundleDigest string `json:"bundle_digest"`
		ImageDigest  string `json:"image_digest"`
		BaseSHA      string `json:"base_sha"`
		Verification string `json:"verification"`
	}
	if json.Unmarshal(body, &out) != nil || out.Verification == "" {
		return uzicli.Exitf(uzicli.ExitGeneric, "malformed holdout verification response")
	}
	p := env.printer(gf)
	if p.Format == uzicli.FormatJSON {
		return p.JSON(out)
	}
	return p.Table(nil, [][]string{
		{"Verification", out.Verification},
		{"Version", fmt.Sprint(out.Version)},
		{"Revision", fmt.Sprint(out.Revision)},
		{"Bundle digest", out.BundleDigest},
		{"Image digest", out.ImageDigest},
		{"Base SHA", out.BaseSHA},
	})
}

func newAdminHoldoutImageCmd(env Env, gf *globalFlags) *cobra.Command {
	group := &cobra.Command{Use: "holdout-image", Short: "View the holdout image allowlist"}
	group.AddCommand(&cobra.Command{
		Use: "list", Short: "List approved holdout image digests (requires an admin_ro token)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := evalHTTP(cmd.Context(), env, gf, http.MethodGet, "/api/admin/holdout-images", nil, false, true)
			if err != nil {
				return err
			}
			var images struct {
				Digests []string `json:"digests"`
			}
			if json.Unmarshal(body, &images) != nil || images.Digests == nil {
				return uzicli.Exitf(uzicli.ExitGeneric, "malformed holdout image list response")
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(images)
			}
			rows := make([][]string, 0, len(images.Digests))
			for _, digest := range images.Digests {
				rows = append(rows, []string{digest})
			}
			return p.Table([]string{"DIGEST"}, rows)
		},
	})
	return group
}
