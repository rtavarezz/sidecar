package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	abls "github.com/AnomalyFi/hypersdk/crypto/bls"
	"github.com/ava-labs/avalanchego/ids"

	"github.com/AnomalyFi/sidecar/arcadia"
	"github.com/AnomalyFi/sidecar/common"
	"github.com/AnomalyFi/sidecar/config"
	"github.com/AnomalyFi/sidecar/da"
	"github.com/AnomalyFi/sidecar/server"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/sirupsen/logrus"
)

var (
	// errors
	errInvalidLoglevel = errors.New("invalid loglevel")

	// defaults
	defaultLogJSON           = os.Getenv("LOG_JSON") != ""
	defaultLogLevel          = common.GetEnv("LOG_LEVEL", "info")
	defaultListenAddr        = common.GetEnv("BOOST_LISTEN_ADDR", "localhost:18550")
	defaultDisableLogVersion = os.Getenv("DISABLE_LOG_VERSION") == "1" // disables adding the version to every log entry
	defaultDebug             = os.Getenv("DEBUG") != ""
	defaultLogServiceTag     = os.Getenv("LOG_SERVICE_TAG")

	// cli flags
	printVersion = flag.Bool("version", false, "only print version")
	logJSON      = flag.Bool("json", defaultLogJSON, "log in JSON format instead of text")
	logLevel     = flag.String("loglevel", defaultLogLevel, "minimum loglevel: trace, debug, info, warn/warning, error, fatal, panic")
	logDebug     = flag.Bool("debug", defaultDebug, "shorthand for '-loglevel debug'")
	logService   = flag.String("log-service", defaultLogServiceTag, "add a 'service=...' tag to all log messages")
	logNoVersion = flag.Bool("log-no-version", defaultDisableLogVersion, "disables adding the version to every log entry")

	listenAddr = flag.String("addr", defaultListenAddr, "listen-address for sidecar server")

	// arcadia
	arcadiaURL = flag.String("arcadia-url", "http://localhost:3000", "arcadia url")
	// this manager bls secret-key is the rollup sequencer secret key, which is used for auth when getPayload
	managerSecretKey = flag.String("manager-secret-key", "0xsk", "manager's bls secret key")
	chainID          = flag.String("chain-id", "0x96", "chain id of the paired rollup")

	// seq
	seqURI                = flag.String("seq-url", "http://seq.url", "seq url")
	seqNetworkID          = flag.Uint64("seq-network-id", 1337, "seq network id")
	seqChainID            = flag.String("seq-chain-id", "2ovyyykSRhNQr3q8kZLsKwKuf1zW26cykpa8wcDN4XETxectxd", "seq chain id")
	seqListenBlockTimeout = flag.Duration("seq-block-timeout", 12*time.Second, "seq listen block timeout")

	// celestia da
	celestiaNamespace   = flag.String("celestia-namespace", "nodekit", "the name space chunks are submitted to")
	celestiaRPCAddr     = flag.String("celestia-url", "http://172.17.0.1:26658", "the rpc url of the celestia light node")
	celestiaAccessToken = flag.String("celestia-access-token", "celestia-access-token", "the token to authenticate the da client")
)

var log = logrus.NewEntry(logrus.New())

// Main starts the sidecar cli
func Main() {
	// parse flags and get started
	flag.Parse()

	// perhaps only print the version
	if *printVersion {
		fmt.Printf("sidecar %s\n", config.Version) //nolint
		return
	}

	err := setupLogging()
	if err != nil {
		flag.Usage()
		log.WithError(err).Fatal("failed setting up logging")
	}

	managerSKBytes, err := hexutil.Decode(*managerSecretKey)
	if err != nil {
		log.WithError(err).Fatal("unable to decode manager secret key")
	}
	managerSK, err := bls.SecretKeyFromBytes(managerSKBytes)
	if err != nil {
		log.WithError(err).Fatal("unable to parse manager secret key")
	}
	managerPK, err := bls.PublicKeyFromSecretKey(managerSK)
	if err != nil {
		log.WithError(err).Fatal("unable to derive manager public key")
	}

	managerASK, err := abls.PrivateKeyFromBytes(managerSKBytes)
	if err != nil {
		log.WithError(err).Fatal("unable to parse hypersdk manager secret key")
	}
	seqChainID, err := ids.FromString(*seqChainID)
	if err != nil {
		log.WithError(err).Fatal("unable to parse SEQ chainID")
	}

	seqCfg := server.SeqClientConfig{
		Logger: log,

		L2ChainID: *chainID,
		Signer:    managerASK,

		SEQURL:                *seqURI,
		SEQNetworkID:          uint32(*seqNetworkID),
		SEQChainID:            seqChainID,
		SEQListenBlockTimeout: *seqListenBlockTimeout,
	}

	seqCli, err := server.NewSeqClient(&seqCfg)
	if err != nil {
		log.WithError(err).Fatal("unable to instantiate SEQ client")
	}

	arcadiaCli, err := arcadia.NewArcadiaClient(log, *arcadiaURL)
	if err != nil {
		log.WithError(err).Fatal("unable to create arcadia client")
	}

	celestiaNamespace, err := da.ConstructCelestiaNamespace([]byte(*celestiaNamespace))
	if err != nil {
		log.WithError(err).Fatal("unable to construct celestia namespace")
	}
	celestiaDA, err := da.NewCelestiaDA(&da.CelestiaConfig{
		NamespaceID: celestiaNamespace,
		RPCAddr:     *celestiaRPCAddr,
		AccessToken: *celestiaAccessToken,
	})
	if err != nil {
		log.WithError(err).Fatal("unable to create celestia da")
	}
	daClient, err := da.NewDAClient(&da.DAClientConfig{
		Logger:    log,
		DA:        celestiaDA,
		SEQParser: seqCli.Parser(),

		RollupChainID: *chainID,
		BlobNamespace: celestiaNamespace,
	})
	if err != nil {
		log.WithError(err).Fatal("unable to create da client")
	}

	opts := server.SidecarServiceOpts{
		Log:           log,
		ListenAddr:    *listenAddr,
		ManagerPubkey: managerPK,
		ChainID:       *chainID,

		DAClient:      daClient,
		SeqClient:     seqCli,
		ArcadiaClient: arcadiaCli,
	}
	service, err := server.NewSidecarService(opts)
	if err != nil {
		log.WithError(err).Fatal("failed creating the server")
	}

	log.Println("listening on", *listenAddr)
	log.Fatal(service.StartHTTPServer())
}

func setupLogging() error {
	// setup logging
	log.Logger.SetOutput(os.Stdout)
	if *logJSON {
		log.Logger.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat: config.RFC3339Milli,
		})
	} else {
		log.Logger.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:   true,
			TimestampFormat: config.RFC3339Milli,
		})
	}
	if *logDebug {
		*logLevel = "debug"
	}
	if *logLevel != "" {
		lvl, err := logrus.ParseLevel(*logLevel)
		if err != nil {
			return fmt.Errorf("%w: %s", errInvalidLoglevel, *logLevel)
		}
		log.Logger.SetLevel(lvl)
	}
	if *logService != "" {
		log = log.WithField("service", *logService)
	}

	// Add version to logs and say hello
	addVersionToLogs := !*logNoVersion
	if addVersionToLogs {
		log = log.WithField("version", config.Version)
		log.Infof("starting sidecar")
	} else {
		log.Infof("starting sidecar %s", config.Version)
	}
	log.Debug("debug logging enabled")
	return nil
}
