#import <Foundation/Foundation.h>
#import <bsm/audit.h>

NS_ASSUME_NONNULL_BEGIN

typedef NS_ENUM(NSInteger, PlainpostVaultAvailability) {
    PlainpostVaultAvailabilityLocked,
    PlainpostVaultAvailabilityUnlocked,
    PlainpostVaultAvailabilityKeyMissing,
    PlainpostVaultAvailabilityKeyAmbiguous,
    PlainpostVaultAvailabilityCiphertextInvalid,
    PlainpostVaultAvailabilityUnsupportedVersion,
};

typedef NS_ENUM(NSInteger, PlainpostXPCErrorCode) {
    PlainpostXPCErrorCodeVaultLocked,
    PlainpostXPCErrorCodeAuthorizationCancelled,
    PlainpostXPCErrorCodeAuthorizationFailed,
    PlainpostXPCErrorCodeVaultKeyMissing,
    PlainpostXPCErrorCodeVaultKeyAmbiguous,
    PlainpostXPCErrorCodeCiphertextInvalid,
    PlainpostXPCErrorCodeUnsupportedVaultVersion,
    PlainpostXPCErrorCodeClientUnauthorized,
    PlainpostXPCErrorCodeInvalidRequest,
    /// `detail` 0 is a generic failure; a positive `detail` is a
    /// `MailActionRefusal` raw value (an archive or delete the service refused).
    PlainpostXPCErrorCodeOperationFailed,
    PlainpostXPCErrorCodeAccountDeletionCleanupPending,
    PlainpostXPCErrorCodeAccountDeletionCompensationFailed,
    /// A Node session broker failure; `detail` carries the positive
    /// `PlainpostNodeSessionFailure` raw value.
    PlainpostXPCErrorCodeNodeSessionFailed,
};

typedef NS_ENUM(NSInteger, PlainpostForegroundOperationKind) {
    PlainpostForegroundOperationKindInboxSync,
    PlainpostForegroundOperationKindHistoricalSync,
    PlainpostForegroundOperationKindAI,
    PlainpostForegroundOperationKindTranslateMessage,
    PlainpostForegroundOperationKindApproveSend,
    PlainpostForegroundOperationKindDenySend,
    PlainpostForegroundOperationKindAccountAdd,
    PlainpostForegroundOperationKindAccountTest,
    PlainpostForegroundOperationKindReplaceAccountCredentials,
    PlainpostForegroundOperationKindDeliverDirectDraft,
    PlainpostForegroundOperationKindDeliverBrowserReply,
    PlainpostForegroundOperationKindArchive,
    PlainpostForegroundOperationKindDelete,
    PlainpostForegroundOperationKindMarkRead,
    PlainpostForegroundOperationKindMarkUnread,
    PlainpostForegroundOperationKindAddLabel,
    PlainpostForegroundOperationKindRemoveLabel,
    PlainpostForegroundOperationKindLabelCommand,
    PlainpostForegroundOperationKindDeleteAccount,
    PlainpostForegroundOperationKindGoogleAccountAdd,
    PlainpostForegroundOperationKindReplaceGoogleAccountCredential,
    PlainpostForegroundOperationKindFlag,
    PlainpostForegroundOperationKindUnflag,
    PlainpostForegroundOperationKindMove,
    PlainpostForegroundOperationKindUploadNodeDraft,
    PlainpostForegroundOperationKindJournalArchiveBatch,
    PlainpostForegroundOperationKindDispatchArchiveBatch,
    PlainpostForegroundOperationKindMicrosoftAccountAdd,
    PlainpostForegroundOperationKindReplaceMicrosoftAccountCredential,
    PlainpostForegroundOperationKindSwitchGoogleAccountToAppPassword,
};

@interface PlainpostVaultStatusDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, readonly) PlainpostVaultAvailability availability;
@property (nonatomic, readonly) NSInteger matchingKeyItemCount;
@property (nonatomic, readonly) NSInteger detail;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                  availability:(PlainpostVaultAvailability)availability
                          matchingKeyItemCount:(NSInteger)matchingKeyItemCount
                                        detail:(NSInteger)detail;
@end

@interface PlainpostXPCErrorDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, readonly) PlainpostXPCErrorCode code;
@property (nonatomic, readonly) NSInteger detail;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                           code:(PlainpostXPCErrorCode)code
                                         detail:(NSInteger)detail;
@end

@interface PlainpostBackgroundJobResultDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, readonly) NSInteger recoveredJobCount;
@property (nonatomic, readonly) NSInteger processedJobCount;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                             recoveredJobCount:(NSInteger)recoveredJobCount
                             processedJobCount:(NSInteger)processedJobCount;
@end

@interface PlainpostDraftSyncRequestDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, copy, readonly) NSString *draftID;
@property (nonatomic, copy, readonly) NSString *mailbox;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                       draftID:(NSString *)draftID
                                       mailbox:(NSString *)mailbox;
@end

@interface PlainpostDraftSyncResultDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, copy, readonly) NSString *draftID;
@property (nonatomic, copy, readonly) NSString *mailbox;
@property (nonatomic, readonly) NSInteger serverDraftUID;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                       draftID:(NSString *)draftID
                                       mailbox:(NSString *)mailbox
                                serverDraftUID:(NSInteger)serverDraftUID;
@end

/// Closed semantic request envelope. `archivedPayload` is bounded and is never
/// included in the object's description or debug description.
@interface PlainpostForegroundOperationRequestDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, readonly) PlainpostForegroundOperationKind kind;
@property (nonatomic, copy, readonly) NSData *archivedPayload;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                           kind:(PlainpostForegroundOperationKind)kind
                                archivedPayload:(NSData *)archivedPayload;
@end

/// Closed semantic result envelope. The payload is bounded and contains no
/// account password result fields.
@interface PlainpostForegroundOperationResultDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, readonly) PlainpostForegroundOperationKind kind;
@property (nonatomic, copy, readonly) NSData *archivedPayload;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                           kind:(PlainpostForegroundOperationKind)kind
                                archivedPayload:(NSData *)archivedPayload;
@end

/// One Node session request the app asks the service broker to send. The
/// body is bounded and is never included in the description.
@interface PlainpostNodeSessionRequestDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, copy, readonly) NSString *method;
@property (nonatomic, copy, readonly) NSString *path;
@property (nonatomic, copy, readonly) NSData *body;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                         method:(NSString *)method
                                           path:(NSString *)path
                                           body:(NSData *)body;
@end

/// The Node's response bytes relayed to the app. Bounded; the body is never
/// included in the description.
@interface PlainpostNodeSessionResponseDTO : NSObject <NSSecureCoding>
@property (nonatomic, readonly) NSInteger schemaVersion;
@property (nonatomic, readonly) NSInteger statusCode;
@property (nonatomic, copy, readonly) NSDictionary<NSString *, NSString *> *headers;
@property (nonatomic, copy, readonly) NSData *body;
- (nullable instancetype)initWithSchemaVersion:(NSInteger)schemaVersion
                                     statusCode:(NSInteger)statusCode
                                        headers:(NSDictionary<NSString *, NSString *> *)headers
                                           body:(NSData *)body;
@end

@protocol PlainpostServiceXPCProtocol
- (void)statusWithReply:(void (^)(PlainpostVaultStatusDTO *_Nullable status,
                                  PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(status(reply:));
- (void)unlockWithReason:(NSString *)reason
                    reply:(void (^)(PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(unlock(reason:reply:));
- (void)lockWithReply:(void (^)(PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(lock(reply:));
- (void)processBackgroundJobsWithReply:
    (void (^)(PlainpostBackgroundJobResultDTO *_Nullable result,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(processBackgroundJobs(reply:));
- (void)syncDraftToServer:
    (PlainpostDraftSyncRequestDTO *)request
                       reply:
    (void (^)(PlainpostDraftSyncResultDTO *_Nullable result,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(syncDraftToServer(_:reply:));
- (void)performForegroundOperation:
    (PlainpostForegroundOperationRequestDTO *)request
                                  reply:
    (void (^)(PlainpostForegroundOperationResultDTO *_Nullable result,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(performForegroundOperation(_:reply:));
- (void)performNodeSessionRequest:
    (PlainpostNodeSessionRequestDTO *)request
                            reply:
    (void (^)(PlainpostNodeSessionResponseDTO *_Nullable response,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(performNodeSessionRequest(_:reply:));
/// The Mac's accounts on its Sync Node (app only): move one to the Node, read the
/// pending switches, check them now, or release every Node account. The request and
/// reply are bounded JSON (`PlainpostNodeAccountCommand` / `PlainpostNodeAccountReply`);
/// a Gmail move's one-time authorization code is the only secret, app to service.
- (void)performNodeAccountCommand:(NSData *)command
                            reply:
    (void (^)(NSData *_Nullable reply,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(performNodeAccountCommand(_:reply:));
/// A trust action on this Mac's Node account (app only): set one up, join, add or remove
/// a device, erase the Node, or read the Sync Node page's state. The service owns the Node
/// session, so the signed trust requests go out from it. The request and reply are bounded,
/// versioned JSON (`PlainpostNodeTrustCommand` / `PlainpostNodeTrustReply`); the join code
/// is the only secret, and it travels app to service or service to app only.
- (void)performNodeTrustCommand:(NSData *)command
                          reply:
    (void (^)(NSData *_Nullable reply,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(performNodeTrustCommand(_:reply:));
/// One core-api-v1 request for the service's writer core (Spec A5: XPC carries opaque core JSON; P4-f2):
/// `envelope` is a request envelope, `submit` picks `submit` over `call`, and `response` is the core's
/// response envelope (a core refusal is a response, not an XPC error). App only; the service admits only
/// the write commands the app issues (`PlainpostCoreRequestPolicy`) and bounds the bytes.
- (void)performCoreRequest:(NSData *)envelope
                    submit:(BOOL)submit
                     reply:(void (^)(NSData *_Nullable response,
                                     PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(performCoreRequest(_:submit:reply:));
/// `performCoreRequest` the app may cancel (P6-u4): tagged with `operationID`, unique on this connection. The
/// service tracks the running request per connection until it answers; `cancelCoreRequest` with the same ID cancels
/// it there (the writer core's `CancelSubmit`), and it answers with an error. A duplicate in-flight ID, or more
/// tracked requests than the service bounds per connection, is refused.
- (void)performCoreRequest:(NSData *)envelope
                    submit:(BOOL)submit
               operationID:(uint64_t)operationID
                     reply:(void (^)(NSData *_Nullable response,
                                     PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(performCoreRequest(_:submit:operationID:reply:));
/// Cancels this connection's tagged core request `operationID` (app only, P6-u4). Another connection's
/// requests are never touched; an unknown or finished ID is a no-op. No reply.
- (void)cancelCoreRequestWithOperationID:(uint64_t)operationID
    NS_SWIFT_NAME(cancelCoreRequest(operationID:));
/// The service's own bundle path and build stamp, captured when it
/// launched (app only). Lets the app tell its own service from another
/// installation's, or from a stale build still running replaced files.
- (void)serviceIdentityWithReply:
    (void (^)(NSString *_Nullable bundlePath,
              NSString *_Nullable buildStamp,
              PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(serviceIdentity(reply:));
/// "Start Over with Saved Sign-ins" (app only): when the vault key is gone
/// for good, archives the saved sign-ins it can no longer open and unlocks a
/// fresh vault. Refused unless no vault key item exists.
- (void)startOverAfterVaultKeyLossWithReason:(NSString *)reason
                                        reply:(void (^)(PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(startOverAfterVaultKeyLoss(reason:reply:));
/// Reset Mail Storage (app only, R4-F4): the service's writer core starts its mail storage over (the
/// old file held aside, never deleted), the storage update runs into it, and the held drafts and
/// outbox come back. The app restarts the service afterwards and opens its mail again.
- (void)resetMailStorageWithReply:(void (^)(PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(resetMailStorage(reply:));
/// Reset Mail Storage's "Reset anyway" (app only, phase 7 decision 6): the same reset, with the core's `force`, after
/// it answered calendar writes still under way; they are carried over as uncertain instead of waited for.
- (void)resetMailStorageAnywayWithReply:(void (^)(PlainpostXPCErrorDTO *_Nullable error))reply
    NS_SWIFT_NAME(resetMailStorageAnyway(reply:));
@end

/// Defensive Objective-C bridge for the private audit-token KVC surface.
@interface PlainpostXPCConnectionAuditTokenBridge : NSObject
+ (nullable NSData *)auditTokenDataForConnection:(NSXPCConnection *)connection;
+ (nullable NSData *)auditTokenDataForObject:(id)object;
+ (NSUInteger)auditTokenSize;
@end

/// Configures class objects at the Objective-C NSXPC boundary.
@interface PlainpostXPCInterfaceConfiguration : NSObject
+ (void)configureServiceInterface:(NSXPCInterface *)interface;
@end

NS_ASSUME_NONNULL_END
