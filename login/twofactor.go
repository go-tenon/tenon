package login

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/ratelimit"
)

// purposeTwoFactor 是等待二次验证的登录在 auth_challenges 中的用途，见 Outcome.Pending。
const purposeTwoFactor Purpose = "two_factor"

// purposeRotateTOTP 是更换 TOTP 验证器设备在 auth_challenges 中的用途，见 RotateTOTP。
const purposeRotateTOTP Purpose = "rotate_totp"

const (
	totpPeriod = 30
	totpDigits = 6
	// pendingAttempts 是一次待完成的登录最多可以输入二次验证码的次数。
	pendingAttempts = 5
	recoveryCount   = 8
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// twoFactorRow 是 auth_two_factor 表中的一行：主体的 TOTP 密钥。
type twoFactorRow struct {
	bun.BaseModel `bun:"table:auth_two_factor,alias:t"`

	SubjectType string    `bun:"subject_type,pk"`
	SubjectID   string    `bun:"subject_id,pk"`
	Secret      string    `bun:"secret,notnull"`
	LastStep    int64     `bun:"last_step,notnull"`
	ConfirmedAt time.Time `bun:"confirmed_at,nullzero"`
	CreatedAt   time.Time `bun:"created_at,notnull"`
}

// recoveryRow 是 auth_recovery_codes 表中的一行：一个恢复码的哈希。
type recoveryRow struct {
	bun.BaseModel `bun:"table:auth_recovery_codes,alias:rc"`

	SubjectType string `bun:"subject_type,pk"`
	SubjectID   string `bun:"subject_id,pk"`
	CodeHash    string `bun:"code_hash,pk"`
}

// TOTPSetup 是开始设置 TOTP 时交给用户的信息。
type TOTPSetup struct {
	Secret string // base32 编码的密钥，供无法扫码时手动输入。
	URI    string // otpauth:// 地址，渲染成二维码，用身份验证器 App 扫描。
}

// TOTPRotate 是开始更换 TOTP 验证器设备时交给用户的信息。
type TOTPRotate struct {
	TOTPSetup
	Token string // 换绑凭证，提交新验证器上的验证码时交给 ConfirmRotateTOTP。
}

// rotateData 是更换 TOTP 验证器设备在 auth_challenges 中保存的新密钥（密文）。
type rotateData struct {
	Secret string `json:"secret"`
}

// SetupTOTP 为 ref 生成新的 TOTP 密钥，返回给用户扫码；用户输入验证器显示的验证码后用 ConfirmTOTP 启用。
// account 是验证器中显示的账号名，例如邮箱；发行者由 Options.IssuerFor 或 Options.Issuer 决定。
// 已启用二次验证时返回 ErrTwoFactorEnabled，更换设备使用 RotateTOTP；正在设置但尚未确认的会被替换。
func (r *Realm) SetupTOTP(ctx context.Context, db bun.IDB, ref identity.Ref, account string) (TOTPSetup, error) {
	if err := r.check(ref); err != nil {
		return TOTPSetup{}, err
	}
	row, err := r.twoFactor(ctx, db, ref.ID)
	if err != nil {
		return TOTPSetup{}, err
	}
	if row != nil && !row.ConfirmedAt.IsZero() {
		return TOTPSetup{}, ErrTwoFactorEnabled.New()
	}
	key := make([]byte, 20)
	rand.Read(key)
	secret := b32.EncodeToString(key)
	row = &twoFactorRow{
		SubjectType: string(r.opts.Type), SubjectID: ref.ID, Secret: r.opts.Crypt.Encrypt(secret), CreatedAt: r.now().UTC(),
	}
	q := upsert(db.NewInsert().Model(row), "subject_type, subject_id", "secret", "last_step", "created_at")
	if _, err := q.Exec(ctx); err != nil {
		return TOTPSetup{}, errors.Wrap(err, "login: save totp")
	}
	return TOTPSetup{Secret: secret, URI: r.otpauthURI(ctx, secret, account)}, nil
}

// RotateTOTP 为已启用二次验证的 ref 生成新的待确认 TOTP 密钥，用于更换验证器设备。
// 确认前原有 TOTP 密钥保持生效；未启用二次验证时返回 ErrTwoFactorDisabled。
func (r *Realm) RotateTOTP(ctx context.Context, db bun.IDB, ref identity.Ref, account string) (TOTPRotate, error) {
	if err := r.check(ref); err != nil {
		return TOTPRotate{}, err
	}
	enabled, err := r.enabled(ctx, db, ref.ID)
	if err != nil {
		return TOTPRotate{}, err
	}
	if !enabled {
		return TOTPRotate{}, ErrTwoFactorDisabled.New()
	}
	key := make([]byte, 20)
	rand.Read(key)
	secret := b32.EncodeToString(key)
	data, err := json.Marshal(rotateData{Secret: r.opts.Crypt.Encrypt(secret)})
	if err != nil {
		return TOTPRotate{}, errors.Wrap(err, "login: encode totp rotate")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return TOTPRotate{}, errors.Wrap(err, "login: new id")
	}
	proofSecret := token()
	now := r.now().UTC()
	row := &challengeRow{
		ID:          id,
		Purpose:     purposeRotateTOTP,
		SubjectType: string(r.opts.Type),
		Tenant:      r.tenant(ctx),
		SubjectID:   ref.ID,
		ProofHash:   sha(proofSecret),
		Data:        string(data),
		ExpiresAt:   now.Add(r.opts.ProofTTL),
		Timestamps:  database.Timestamps{CreatedAt: now},
	}
	if _, err := db.NewInsert().Model(row).Exec(ctx); err != nil {
		return TOTPRotate{}, errors.Wrap(err, "login: save totp rotate")
	}
	return TOTPRotate{
		TOTPSetup: TOTPSetup{Secret: secret, URI: r.otpauthURI(ctx, secret, account)},
		Token:     id.String() + "." + proofSecret,
	}, nil
}

// ConfirmRotateTOTP 用新验证器显示的验证码确认 RotateTOTP 的密钥，替换原有 TOTP 密钥并重新生成 8 个恢复码。
// 一次换绑凭证最多可尝试 5 次；凭证无效、过期、已用过或不属于 ref 时返回 ErrInvalidProof；
// 验证码不正确时返回 ErrInvalidCode；账号未启用二次验证时返回 ErrTwoFactorDisabled。
func (r *Realm) ConfirmRotateTOTP(ctx context.Context, db bun.IDB, ref identity.Ref, token, code string) ([]string, error) {
	if err := r.check(ref); err != nil {
		return nil, err
	}
	c, err := r.proof(ctx, db, token, purposeRotateTOTP)
	if err != nil {
		return nil, err
	}
	if c.SubjectID != ref.ID {
		return nil, ErrInvalidProof.New()
	}
	if err := r.attemptPending(ctx, c); err != nil {
		return nil, err
	}
	enabled, err := r.enabled(ctx, db, ref.ID)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, ErrTwoFactorDisabled.New()
	}
	var data rotateData
	if err := json.Unmarshal([]byte(c.Data), &data); err != nil {
		return nil, errors.Wrap(err, "login: decode totp rotate")
	}
	step, ok, err := r.matchTOTP(data.Secret, code, -1)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrInvalidCode.New()
	}
	now := r.now().UTC()
	if _, err := db.NewUpdate().Model((*twoFactorRow)(nil)).
		Set("secret = ?", data.Secret).
		Set("last_step = ?", step).
		Set("confirmed_at = ?", now).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Exec(ctx); err != nil {
		return nil, errors.Wrap(err, "login: rotate totp")
	}
	codes, err := r.newRecoveryCodes(ctx, db, ref.ID)
	if err != nil {
		return nil, err
	}
	if err := r.complete(ctx, db, c); err != nil {
		return nil, err
	}
	if err := r.recordEvent(ctx, db, Event{
		Tenant:    r.tenant(ctx),
		SubjectID: ref.ID,
		Event:     EventTwoFactorEnabled,
		Method:    MethodTOTP,
	}); err != nil {
		return nil, err
	}
	return codes, nil
}

// issuer 返回当前上下文的 TOTP 发行者名称。
func (r *Realm) issuer(ctx context.Context) string {
	if r.opts.IssuerFor != nil {
		if s := strings.TrimSpace(r.opts.IssuerFor(ctx)); s != "" {
			return s
		}
	}
	return r.opts.Issuer
}

// otpauthURI 返回 Google Authenticator 等验证器认可的 otpauth://totp/ 地址。
func (r *Realm) otpauthURI(ctx context.Context, secret, account string) string {
	label := account
	q := url.Values{"secret": {secret}, "algorithm": {"SHA1"}, "digits": {fmt.Sprint(totpDigits)}, "period": {fmt.Sprint(totpPeriod)}}
	if issuer := r.issuer(ctx); issuer != "" {
		label = issuer + ":" + account
		q.Set("issuer", issuer)
	}
	return (&url.URL{Scheme: "otpauth", Host: "totp", Path: "/" + label, RawQuery: q.Encode()}).String()
}

// ConfirmTOTP 用验证器显示的验证码确认 SetupTOTP 的密钥，启用二次验证，返回新生成的恢复码。
// 恢复码只在这里和 RegenerateRecoveryCodes 返回明文，请提示用户妥善保存。
// 没有正在设置的密钥时返回 ErrTwoFactorDisabled，验证码不正确时返回 ErrInvalidCode。
func (r *Realm) ConfirmTOTP(ctx context.Context, db bun.IDB, ref identity.Ref, code string) ([]string, error) {
	return r.confirmTOTP(ctx, db, ref, r.tenant(ctx), code)
}

// confirmTOTP 确认 TOTP 密钥、生成恢复码并在 db 上写入二次验证启用事件。
func (r *Realm) confirmTOTP(ctx context.Context, db bun.IDB, ref identity.Ref, tenant, code string) ([]string, error) {
	if err := r.check(ref); err != nil {
		return nil, err
	}
	row, err := r.twoFactor(ctx, db, ref.ID)
	switch {
	case err != nil:
		return nil, err
	case row == nil:
		return nil, ErrTwoFactorDisabled.New()
	case !row.ConfirmedAt.IsZero():
		return nil, ErrTwoFactorEnabled.New()
	}
	ok, err := r.useTOTP(ctx, db, row, code)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrInvalidCode.New()
	}
	_, err = db.NewUpdate().Model((*twoFactorRow)(nil)).Set("confirmed_at = ?", r.now().UTC()).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Exec(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "login: confirm totp")
	}
	codes, err := r.newRecoveryCodes(ctx, db, ref.ID)
	if err != nil {
		return nil, err
	}
	if err := r.recordEvent(ctx, db, Event{
		Tenant:    tenant,
		SubjectID: ref.ID,
		Event:     EventTwoFactorEnabled,
		Method:    MethodTOTP,
	}); err != nil {
		return nil, err
	}
	return codes, nil
}

// RegenerateRecoveryCodes 作废 ref 现有的恢复码并生成新的一组。未启用二次验证时返回 ErrTwoFactorDisabled。
func (r *Realm) RegenerateRecoveryCodes(ctx context.Context, db bun.IDB, ref identity.Ref) ([]string, error) {
	if err := r.check(ref); err != nil {
		return nil, err
	}
	if enabled, err := r.enabled(ctx, db, ref.ID); err != nil {
		return nil, err
	} else if !enabled {
		return nil, ErrTwoFactorDisabled.New()
	}
	return r.newRecoveryCodes(ctx, db, ref.ID)
}

// newRecoveryCodes 替换主体的恢复码，返回明文。
func (r *Realm) newRecoveryCodes(ctx context.Context, db bun.IDB, subjectID string) ([]string, error) {
	if _, err := db.NewDelete().Model((*recoveryRow)(nil)).
		Where("subject_type = ? AND subject_id = ?", r.opts.Type, subjectID).Exec(ctx); err != nil {
		return nil, errors.Wrap(err, "login: delete recovery codes")
	}
	codes := make([]string, recoveryCount)
	rows := make([]recoveryRow, recoveryCount)
	for i := range codes {
		b := make([]byte, 7)
		rand.Read(b)
		raw := strings.ToLower(b32.EncodeToString(b))[:10]
		codes[i] = raw[:5] + "-" + raw[5:]
		rows[i] = recoveryRow{SubjectType: string(r.opts.Type), SubjectID: subjectID, CodeHash: r.recoveryHash(r.recoveryKeys[0], subjectID, raw)}
	}
	if _, err := db.NewInsert().Model(&rows).Exec(ctx); err != nil {
		return nil, errors.Wrap(err, "login: save recovery codes")
	}
	return codes, nil
}

// RecoveryCodesLeft 返回 ref 还未使用的恢复码个数，用于提醒用户重新生成。
func (r *Realm) RecoveryCodesLeft(ctx context.Context, ref identity.Ref) (int, error) {
	if err := r.check(ref); err != nil {
		return 0, err
	}
	n, err := r.db.NewSelect().Model((*recoveryRow)(nil)).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Count(ctx)
	return int(n), errors.Wrap(err, "login: count recovery codes")
}

// TwoFactorEnabled 报告 ref 是否启用了二次验证。
func (r *Realm) TwoFactorEnabled(ctx context.Context, ref identity.Ref) (bool, error) {
	if err := r.check(ref); err != nil {
		return false, err
	}
	return r.enabled(ctx, r.db, ref.ID)
}

// TwoFactorEnabledMany 批量查询 subjectIDs 的二次验证启用状态，返回已启用的主体 ID 集合（map[subjectID]true）。
func (r *Realm) TwoFactorEnabledMany(ctx context.Context, subjectIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(subjectIDs))
	if len(subjectIDs) == 0 {
		return out, nil
	}
	var ids []string
	err := r.db.NewSelect().Model((*twoFactorRow)(nil)).Column("subject_id").
		Where("subject_type = ? AND subject_id IN (?) AND confirmed_at IS NOT NULL", r.opts.Type, bun.List(subjectIDs)).
		Scan(ctx, &ids)
	if err != nil {
		return nil, errors.Wrap(err, "login: find two-factor many")
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// DisableTwoFactor 关闭 ref 的二次验证，删除密钥和恢复码。应用通常先用 Confirm 或 CheckTwoFactor 再次确认身份。
func (r *Realm) DisableTwoFactor(ctx context.Context, db bun.IDB, ref identity.Ref) error {
	if err := r.check(ref); err != nil {
		return err
	}
	enabled, err := r.enabled(ctx, db, ref.ID)
	if err != nil {
		return err
	}
	if err := r.forgetTwoFactor(ctx, db, ref.ID); err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	return r.recordEvent(ctx, db, Event{
		Tenant:    r.tenant(ctx),
		SubjectID: ref.ID,
		Event:     EventTwoFactorDisabled,
		Method:    MethodTOTP,
	})
}

// forgetTwoFactor 删除主体的 TOTP 密钥和恢复码。
func (r *Realm) forgetTwoFactor(ctx context.Context, db bun.IDB, subjectID string) error {
	for _, model := range []any{(*twoFactorRow)(nil), (*recoveryRow)(nil)} {
		_, err := db.NewDelete().Model(model).Where("subject_type = ? AND subject_id = ?", r.opts.Type, subjectID).Exec(ctx)
		if err != nil {
			return errors.Wrap(err, "login: disable two-factor")
		}
	}
	return nil
}

// CheckTwoFactor 校验 ref 的 TOTP 验证码或恢复码，返回用到的方式（MethodTOTP 或 MethodRecovery），
// 恢复码用过即作废，同一个 TOTP 验证码也只能用一次。用于敏感操作前再次确认身份，返回的方式交给 apitoken 的 Confirm。
// 不正确时返回 ErrInvalidCode，未启用时返回 ErrTwoFactorDisabled；
// 失败次数由 Options.Attempts 限制，成功后清零。
func (r *Realm) CheckTwoFactor(ctx context.Context, ref identity.Ref, code string) (string, error) {
	if err := r.check(ref); err != nil {
		return "", err
	}
	key, err := r.allowTwoFactor(ctx, ref.ID)
	if err != nil {
		return "", err
	}
	method, err := r.verifyTwoFactor(ctx, r.db, ref.ID, code)
	if err != nil {
		return "", err
	}
	return method, r.opts.Attempts.Reset(ctx, key)
}

// twoFactorLimitKey 返回 subjectID 的二次验证尝试限流键。
func (r *Realm) twoFactorLimitKey(subjectID string) string {
	return string(r.opts.Type) + "|two_factor|" + subjectID
}

// allowTwoFactor 消耗 subjectID 的一次二次验证尝试次数，返回限流键；超出限制时返回 ratelimit.ErrExceeded。
func (r *Realm) allowTwoFactor(ctx context.Context, subjectID string) (string, error) {
	key := r.twoFactorLimitKey(subjectID)
	if err := r.opts.Attempts.Allow(ctx, key); err != nil {
		return "", err
	}
	return key, nil
}

// verifyTwoFactor 在 db 上校验 TOTP 验证码或恢复码，返回用到的方式（MethodTOTP 或 MethodRecovery）。
func (r *Realm) verifyTwoFactor(ctx context.Context, db bun.IDB, subjectID, code string) (string, error) {
	row, err := r.twoFactor(ctx, db, subjectID)
	if err != nil {
		return "", err
	}
	if row == nil || row.ConfirmedAt.IsZero() {
		return "", ErrTwoFactorDisabled.New()
	}
	method := MethodTOTP
	ok, err := r.useTOTP(ctx, db, row, code)
	if err == nil && !ok {
		method = MethodRecovery
		ok, err = r.useRecoveryCode(ctx, db, subjectID, code)
	}
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrInvalidCode.New()
	}
	return method, nil
}

// preparePending 校验待完成登录凭证并累计尝试次数，返回验证行和已通过的验证方式。
func (r *Realm) preparePending(ctx context.Context, pending string, purpose Purpose) (*challengeRow, []string, error) {
	c, err := r.proof(ctx, r.db, pending, purpose)
	if err != nil {
		return nil, nil, err
	}
	if err := r.attemptPending(ctx, c); err != nil {
		if errors.Is(err, ErrInvalidProof) {
			if recErr := r.recordEvent(ctx, r.db, Event{
				Tenant:         c.Tenant,
				SubjectID:      c.SubjectID,
				Event:          EventSignInFailed,
				Method:         MethodTOTP,
				Reason:         ReasonInvalidProof,
				IdentifierKind: c.Kind,
				Identifier:     c.Value,
			}); recErr != nil {
				return nil, nil, recErr
			}
		}
		return nil, nil, err
	}
	methods, err := c.methods()
	if err != nil {
		return nil, nil, err
	}
	return c, methods, nil
}

// TwoFactor 用 TOTP 验证码或恢复码完成等待二次验证的登录（Outcome.Pending），返回登录成功的主体。
// 一次待完成的登录最多可以输错 5 次，之后需要重新登录；pending 无效、已过期或已用过时返回 ErrInvalidProof。
// 校验二次验证码和完成待验证登录在同一个事务中执行，失败时不会提前消耗恢复码。
func (r *Realm) TwoFactor(ctx context.Context, pending, code string) (Outcome, error) {
	c, methods, err := r.preparePending(ctx, pending, purposeTwoFactor)
	if err != nil {
		return Outcome{}, err
	}
	key, err := r.allowTwoFactor(ctx, c.SubjectID)
	if err != nil {
		if errors.Is(err, ratelimit.ErrExceeded) {
			if recErr := r.recordEvent(ctx, r.db, Event{
				Tenant:         c.Tenant,
				SubjectID:      c.SubjectID,
				Event:          EventSignInFailed,
				Method:         MethodTOTP,
				Reason:         ReasonRateLimited,
				IdentifierKind: c.Kind,
				Identifier:     c.Value,
			}); recErr != nil {
				return Outcome{}, recErr
			}
		}
		return Outcome{}, err
	}
	var method string
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var verifyErr error
		method, verifyErr = r.verifyTwoFactor(ctx, tx, c.SubjectID, code)
		if verifyErr != nil {
			return verifyErr
		}
		return r.complete(ctx, tx, c)
	})
	if err != nil {
		if errors.Is(err, ErrInvalidCode) {
			if recErr := r.recordEvent(ctx, r.db, Event{
				Tenant:         c.Tenant,
				SubjectID:      c.SubjectID,
				Event:          EventSignInFailed,
				Method:         MethodTOTP,
				Reason:         ReasonInvalidCode,
				IdentifierKind: c.Kind,
				Identifier:     c.Value,
			}); recErr != nil {
				return Outcome{}, recErr
			}
		}
		return Outcome{}, err
	}
	if err := r.opts.Attempts.Reset(ctx, key); err != nil {
		return Outcome{}, err
	}
	return r.signedIn(ctx, c.SubjectID, c.Tenant, c.identifier(), append(methods, method)...)
}

// pendingData 是等待二次验证的登录记下的第一步验证方式。
type pendingData struct {
	Methods []string `json:"methods"`
}

// authenticated 在身份得到证明后调用，决定是登录成功，还是先完成二次验证（Outcome.Pending）或先启用它（Outcome.Enroll）。
// methods 是已经通过的验证方式；local 表示由本 Realm 验证（密码、验证码），这时只要启用了二次验证就要求第二步，
// 第三方登录只在 Policy.RequireTwoFactor 要求时才要求。db 是保存待完成登录的数据库，注册时是应用的事务。
func (r *Realm) authenticated(ctx context.Context, db bun.IDB, subjectID, tenant string, local bool, ident Identifier, methods ...string) (Outcome, error) {
	out, more, err := r.secondFactor(ctx, db, subjectID, tenant, local, ident, methods)
	if err != nil || more {
		return out, err
	}
	return r.signedIn(ctx, subjectID, tenant, ident, methods...)
}

// secondFactor 判断第一步验证通过之后是否还要二次验证（Pending）或先启用二次验证（Enroll）：
// 需要时 more 为 true，返回对应的 Outcome；不需要时可以直接登录。
func (r *Realm) secondFactor(ctx context.Context, db bun.IDB, subjectID, tenant string, local bool, ident Identifier, methods []string) (out Outcome, more bool, err error) {
	if (identity.Auth{Methods: methods}).TwoFactor() {
		return Outcome{}, false, nil
	}
	enabled, err := r.enabled(ctx, db, subjectID)
	if err != nil {
		return Outcome{}, false, err
	}
	p, err := r.policy(ctx)
	if err != nil {
		return Outcome{}, false, err
	}
	required := p.RequireTwoFactor
	switch {
	case enabled && (local || required):
		pending, err := r.challenge(ctx, db, purposeTwoFactor, subjectID, tenant, ident, methods)
		return Outcome{Pending: pending}, true, err
	case required:
		enroll, err := r.challenge(ctx, db, purposeEnroll, subjectID, tenant, ident, methods)
		return Outcome{Enroll: enroll}, true, err
	}
	return Outcome{}, false, nil
}

// challenge 保存一次待完成的登录（二次验证或启用二次验证），记下已经通过的验证方式和登录标识，返回交给客户端的凭证。
func (r *Realm) challenge(ctx context.Context, db bun.IDB, purpose Purpose, subjectID, tenant string, ident Identifier, methods []string) (string, error) {
	data, err := json.Marshal(pendingData{Methods: methods})
	if err != nil {
		return "", errors.Wrap(err, "login: encode pending login")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return "", errors.Wrap(err, "login: new id")
	}
	secret := token()
	now := r.now().UTC()
	row := &challengeRow{
		ID: id, Purpose: purpose, SubjectType: string(r.opts.Type), Tenant: tenant, SubjectID: subjectID,
		Kind: ident.Kind, Value: ident.Value,
		ProofHash: sha(secret), Data: string(data), ExpiresAt: now.Add(r.opts.ProofTTL), Timestamps: database.Timestamps{CreatedAt: now},
	}
	if _, err := db.NewInsert().Model(row).Exec(ctx); err != nil {
		return "", errors.Wrap(err, "login: save pending login")
	}
	return id.String() + "." + secret, nil
}

// attemptPending 为待完成的登录 c 计一次尝试，超过 pendingAttempts 次或已经完成时返回 ErrInvalidProof。
func (r *Realm) attemptPending(ctx context.Context, c *challengeRow) error {
	n, err := affected(r.db.NewUpdate().Model((*challengeRow)(nil)).Set("attempts = attempts + 1").
		Where("id = ?", c.ID).Where("attempts < ?", pendingAttempts).Where("completed_at IS NULL").Exec(ctx))
	if err != nil {
		return errors.Wrap(err, "login: count attempt")
	}
	if n == 0 {
		return ErrInvalidProof.New()
	}
	return nil
}

// methods 返回待完成的登录已经通过的验证方式。
func (c *challengeRow) methods() ([]string, error) {
	var data pendingData
	if err := json.Unmarshal([]byte(c.Data), &data); err != nil {
		return nil, errors.Wrap(err, "login: decode pending login")
	}
	return data.Methods, nil
}

// twoFactor 读取主体的 TOTP 设置，没有时返回 nil。
func (r *Realm) twoFactor(ctx context.Context, db bun.IDB, subjectID string) (*twoFactorRow, error) {
	var row twoFactorRow
	err := db.NewSelect().Model(&row).Where("subject_type = ? AND subject_id = ?", r.opts.Type, subjectID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrap(err, "login: find two-factor")
	}
	return &row, nil
}

// enabled 报告主体是否已经启用二次验证：TOTP 已经确认。
func (r *Realm) enabled(ctx context.Context, db bun.IDB, subjectID string) (bool, error) {
	row, err := r.twoFactor(ctx, db, subjectID)
	return row != nil && !row.ConfirmedAt.IsZero(), err
}

// matchTOTP 解密 encryptedSecret 并按前后一个时间步校验 6 位验证码，跳过不大于 afterStep 的时间步，匹配时返回对应时间步与 true。
func (r *Realm) matchTOTP(encryptedSecret, code string, afterStep int64) (int64, bool, error) {
	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return 0, false, nil
	}
	secret, err := r.opts.Crypt.Decrypt(encryptedSecret)
	if err != nil {
		return 0, false, errors.Wrap(err, "login: decrypt totp secret")
	}
	key, err := b32.DecodeString(secret)
	if err != nil {
		return 0, false, errors.Wrap(err, "login: decode totp secret")
	}
	now := r.now().Unix() / totpPeriod
	for step := now - 1; step <= now+1; step++ {
		if step <= afterStep {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(totp(key, step)), []byte(code)) == 1 {
			return step, true, nil
		}
	}
	return 0, false, nil
}

// useTOTP 校验 TOTP 验证码，允许前后各一个时间步的时钟误差；通过的时间步必须晚于上次使用的，
// 并用条件更新记下，并发提交同一个验证码只有一次通过。
func (r *Realm) useTOTP(ctx context.Context, db bun.IDB, row *twoFactorRow, code string) (bool, error) {
	step, ok, err := r.matchTOTP(row.Secret, code, row.LastStep)
	if err != nil || !ok {
		return false, err
	}
	n, err := affected(db.NewUpdate().Model((*twoFactorRow)(nil)).Set("last_step = ?", step).
		Where("subject_type = ? AND subject_id = ?", row.SubjectType, row.SubjectID).
		Where("last_step < ?", step).Exec(ctx))
	if err != nil {
		return false, errors.Wrap(err, "login: use totp")
	}
	return n > 0, nil
}

// totp 返回 RFC 6238 的验证码：HMAC-SHA1，6 位数字。
func totp(key []byte, step int64) string {
	m := hmac.New(sha1.New, key)
	_ = binary.Write(m, binary.BigEndian, step)
	sum := m.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, v%1_000_000)
}

// useRecoveryCode 在 db 上校验并作废一个恢复码，输入中的空白和连字符被忽略，不区分大小写。
func (r *Realm) useRecoveryCode(ctx context.Context, db bun.IDB, subjectID, code string) (bool, error) {
	raw := strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
	if len(raw) != 10 {
		return false, nil
	}
	for _, key := range r.recoveryKeys {
		n, err := affected(db.NewDelete().Model((*recoveryRow)(nil)).
			Where("subject_type = ? AND subject_id = ?", r.opts.Type, subjectID).
			Where("code_hash = ?", r.recoveryHash(key, subjectID, raw)).Exec(ctx))
		if err != nil {
			return false, errors.Wrap(err, "login: use recovery code")
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// recoveryHash 是恢复码的 HMAC-SHA256，绑定主体。
func (r *Realm) recoveryHash(key []byte, subjectID, raw string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(subjectID))
	m.Write([]byte{0})
	m.Write([]byte(raw))
	return hex.EncodeToString(m.Sum(nil))
}
