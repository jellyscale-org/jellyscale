package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"jellyscale/internal/config"
	"jellyscale/internal/store"
)

// answering is a store that can say why its location does not answer.
type answering interface {
	store.Store
	Check(ctx context.Context) string
}

// runLocationCheck runs every start check of every role, and asks each
// location whether it answers. It writes nothing.
func runLocationCheck(args []string) {
	path := configFlag(args)
	cfg, err := config.Read(path)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	var problems []string
	if _, err := config.Password(); err != nil {
		problems = append(problems, err.Error())
	}
	if _, _, err := config.IdentitySecrets(); err != nil {
		problems = append(problems, err.Error())
	}
	if len(cfg.Locations) == 0 {
		problems = append(problems, config.NoLocations(path)...)
	}
	credentials, missing := config.LocationCredentials(cfg.Locations)
	problems = append(problems, missing...)
	problems = append(problems, config.Overlaps(cfg.Locations)...)
	if len(problems) > 0 {
		fmt.Println(strings.Join(problems, "\n"))
		os.Exit(1)
	}
	silent := false
	for _, location := range cfg.Locations {
		opened, err := openLocation(location, cfg.Made, credentials[location.Name])
		if err != nil {
			fmt.Printf("Not started: %s.\n", err)
			os.Exit(1)
		}
		reason := opened.Check(context.Background())
		if reason == "" {
			fmt.Printf("Location %s answers.\n", location.Name)
			continue
		}
		silent = true
		fmt.Printf("Location %s does not answer: %s. %s\n", location.Name, reason, advice(location))
	}
	if silent {
		os.Exit(1)
	}
}

// openLocation is the Store of a location that has passed its checks.
func openLocation(location config.Location, made string, credentials config.Credentials) (answering, error) {
	if location.Kind == "disk" {
		folder := store.NewPosix(location.Path)
		folder.Name, folder.Made = location.Name, location.Name == made
		return folder, nil
	}
	return store.NewS3(store.S3Location{
		Name: location.Name, Endpoint: location.Endpoint, Bucket: location.Bucket, Region: location.Region, Prefix: location.Prefix,
		AccessKeyID: credentials.AccessKeyID, SecretAccessKey: credentials.SecretAccessKey,
	})
}

func advice(location config.Location) string {
	if location.Kind == "disk" {
		return fmt.Sprintf("Check location.%s.path.", location.Name)
	}
	return fmt.Sprintf("Check location.%s.endpoint, .bucket, .prefix and .region, and the JELLYSCALE_LOCATION_%s_ variables.", location.Name, strings.ToUpper(location.Name))
}
