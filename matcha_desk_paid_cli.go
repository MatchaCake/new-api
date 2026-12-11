package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/joho/godotenv"
)

func runMatchaDeskPaymentCommand(args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "matcha-desk-paid-backfill":
		return runMatchaDeskPaidBackfill(args[1:]), true
	default:
		return 0, false
	}
}

func runMatchaDeskPaidBackfill(args []string) int {
	flags := flag.NewFlagSet("matcha-desk-paid-backfill", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	apply := flags.Bool("apply", false, "write the verified historical eligibility rows")
	dryRun := flags.Bool("dry-run", false, "report verified rows without writing (default)")
	prepare := flags.Bool("prepare", false, "create the matcha desk paid tables explicitly")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || (*dryRun && (*apply || *prepare)) {
		fmt.Fprintln(os.Stderr, "matcha-desk-paid-backfill: invalid combination of modes or inputs")
		return 2
	}

	originalArgs := os.Args
	os.Args = []string{originalArgs[0]}
	defer func() { os.Args = originalArgs }()
	_ = godotenv.Load(".env")
	common.InitEnv()
	closeDatabases, err := model.InitMatchaDeskPaidCLI()
	if err != nil {
		fmt.Fprintln(os.Stderr, "matcha-desk-paid-backfill: database initialization failed")
		return 1
	}
	defer func() {
		if closeErr := closeDatabases(); closeErr != nil {
			fmt.Fprintln(os.Stderr, "matcha-desk-paid-backfill: database close failed")
		}
	}()

	if *prepare {
		if err := model.PrepareMatchaDeskPaidSchema(); err != nil {
			fmt.Fprintln(os.Stderr, "matcha-desk-paid-backfill: schema preparation failed")
			return 1
		}
		if !*apply {
			fmt.Println("matcha-desk-paid-backfill prepared=true")
			return 0
		}
	}
	if !model.MatchaDeskPaidSchemaReady() {
		fmt.Fprintln(os.Stderr, "matcha-desk-paid-backfill: schema not prepared; run new-api matcha-desk-paid-backfill --prepare")
		return 2
	}

	stats, err := model.BackfillMatchaDeskPaid(*apply)
	if err != nil {
		fmt.Fprintln(os.Stderr, "matcha-desk-paid-backfill: backfill failed")
		return 1
	}
	fmt.Printf("matcha-desk-paid-backfill apply=%t scanned=%d eligible=%d manual=%d skipped=%d accounts=%d marked=%d\n",
		*apply, stats.Scanned, stats.Eligible, stats.Manual, stats.Skipped, stats.Accounts, stats.Marked)
	return 0
}
