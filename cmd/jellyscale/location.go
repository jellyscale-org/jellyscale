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
	var cfg config.Config
	defer reportCrash(&cfg)
	path := configFlag(args)
	cfg = readConfig(path)
	var problems []string
	password, err := config.Password()
	if err != nil {
		problems = append(problems, err.Error())
	}
	clientSecret, sealKey, err := config.IdentitySecrets()
	if err != nil {
		problems = append(problems, err.Error())
	}
	credentials, unusable := checkLocations(path, cfg)
	secrets := append([]string{password, clientSecret}, sealKeySecrets(sealKey)...)
	secrets = append(secrets, locationSecrets(credentials)...)
	configureLogs(cfg, secrets...)
	if problems = append(problems, unusable...); len(problems) > 0 {
		refuse(problems...)
	}
	if _, allAnswer := askLocations(cfg, credentials); !allAnswer {
		os.Exit(1)
	}
}

// checkLocations are the checks a role that uses locations makes before it
// reaches any: that there are some, with their credentials, and none overlap.
func checkLocations(path string, cfg config.Config) (map[string]config.Credentials, []string) {
	var problems []string
	if len(cfg.Locations) == 0 {
		problems = append(problems, config.NoLocations(path)...)
	}
	credentials, missing := config.LocationCredentials(cfg.Locations)
	problems = append(problems, missing...)
	return credentials, append(problems, config.Overlaps(cfg.Locations)...)
}

// askLocations opens each location and says whether it answers. One that does
// not stops nothing.
func askLocations(cfg config.Config, credentials map[string]config.Credentials) (opened map[string]answering, allAnswer bool) {
	opened, allAnswer = map[string]answering{}, true
	for _, location := range cfg.Locations {
		files, err := openLocation(location, cfg.Made, credentials[location.Name])
		if err != nil {
			logStartDetail(cfg, "could not open location "+location.Name, err)
			refuse(fmt.Sprintf("Not started: %s.", err))
		}
		opened[location.Name] = files
		reason := files.Check(context.Background())
		if reason == "" {
			fmt.Printf("Location %s answers.\n", location.Name)
			continue
		}
		allAnswer = false
		fmt.Printf("Location %s does not answer: %s. %s\n", location.Name, reason, advice(location))
	}
	return opened, allAnswer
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
