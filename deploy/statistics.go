package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/neorpc"
	"github.com/nspcc-dev/neo-go/pkg/rpcclient/invoker"
	"github.com/nspcc-dev/neo-go/pkg/rpcclient/notary"
	"github.com/nspcc-dev/neo-go/pkg/rpcclient/unwrap"
	"github.com/nspcc-dev/neo-go/pkg/util"
	"github.com/nspcc-dev/neo-go/pkg/wallet"
	"go.uber.org/zap"
)

const (
	methodStatisticsMigrate        = "migrate"
	methodStatisticsMigrationState = "migrationState"

	statisticsMigrationDone = 2
	// Bounded batch size keeping each migration transaction under Neo's default
	// 20 GAS MaxGasInvoke limit on mainnet dumps.
	statisticsMigrationBatchSize = 30
)

type migrateStatisticsPrm struct {
	logger             *zap.Logger
	blockchain         Blockchain
	monitor            *blockchainMonitor
	localAcc           *wallet.Account
	committee          keys.PublicKeys
	proxyContract      util.Uint160
	statisticsContract util.Uint160
	tryMigrate         bool
}

func migrateStatisticsContract(ctx context.Context, prm migrateStatisticsPrm) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	inv := invoker.New(prm.blockchain, nil)

	var (
		alphabetActor *notary.Actor
		txMonitor     *transactionGroupMonitor
	)
	if prm.tryMigrate {
		var err error
		alphabetActor, err = newProxyAlphabetNotaryActor(prm.blockchain, prm.localAcc, prm.committee, prm.proxyContract)
		if err != nil {
			return fmt.Errorf("create Notary service client for statistics migration: %w", err)
		}

		txMonitor = newTransactionGroupMonitor(alphabetActor)
	}

	var err error
	for ; ; err = prm.monitor.waitForNextBlock(ctx) {
		if err != nil {
			return fmt.Errorf("wait for statistics contract migration: %w", err)
		}

		state, err := unwrap.BigInt(inv.Call(prm.statisticsContract, methodStatisticsMigrationState))
		if err != nil {
			prm.logger.Error("failed to query statistics migration state, will try again later", zap.Error(err))
			continue
		}

		if state.Int64() == statisticsMigrationDone {
			return nil
		}

		if !prm.tryMigrate {
			prm.logger.Info("statistics migration is not complete yet, waiting for leader to finish",
				zap.Int64("state", state.Int64()))
			continue
		}

		if txMonitor.isPending() {
			prm.logger.Info("previously sent Notary request migrating statistics is still pending, will wait for the outcome")
			continue
		}

		prm.logger.Info("sending Notary request for statistics migration batch...",
			zap.Int64("state", state.Int64()), zap.Int("batchSize", statisticsMigrationBatchSize))

		mainTxID, fallbackTxID, vub, err := alphabetActor.Notarize(
			alphabetActor.MakeCall(prm.statisticsContract, methodStatisticsMigrate, statisticsMigrationBatchSize),
		)
		if err != nil {
			if errors.Is(err, neorpc.ErrInsufficientFunds) {
				prm.logger.Info("insufficient Notary balance to migrate statistics, will try again later")
			} else {
				prm.logger.Error("failed to send Notary request migrating statistics, will try again later", zap.Error(err))
			}
			continue
		}

		prm.logger.Info("Notary request migrating statistics has been successfully sent, will wait for the outcome",
			zap.Stringer("main tx", mainTxID), zap.Stringer("fallback tx", fallbackTxID), zap.Uint32("vub", vub))

		txMonitor.trackPendingTransactionsAsync(ctx, vub, mainTxID, fallbackTxID)
	}
}
