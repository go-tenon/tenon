package login

import (
	"context"
	"encoding/json"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/database"
)

// purposeExternal 是尚未绑定的第三方账号在 auth_challenges 中的用途，见 External。
const purposeExternal Purpose = "external"

// External 是第三方提供方确认过的账号，例如 login/oauth 校验 ID token 得到的结果，
// 或者应用用 OAuth 2.0 读取的 GitHub、微信账号。
type External struct {
	Provider      string         // 提供方的名称，例如 google、apple、github、wechat，作为登录标识的 Kind：小写字母开头，只含小写字母、数字和下划线，email、phone、username 为保留名称。
	Subject       string         // 对方的用户 ID，例如 OpenID Connect 的 sub、GitHub 的数字 id、微信的 unionid。只用 ID：邮箱和用户名都可能变化。
	Email         string         // 对方提供的邮箱
	EmailVerified bool           // 对方确认过 Email 属于这个用户
	Name          string         // 对方提供的显示名称，供注册页预填，不参与登录。
	Claims        map[string]any // ID token 的全部声明（login/oauth 的 OpenID Connect 提供方填写），或 Account 读到的原始资料，供应用读取 groups 等字段，例如每次登录时把企业 IdP 的分组同步为角色。它只供应用使用。
	TwoFactor     bool           // 提供方在这次登录中做过多因素认证，由应用按 Claims 判断后设置，例如 ID token 的 amr 含 mfa、otp 或 hwk；各家 IdP 的写法不同，框架不自己解读。设置后这次登录的 Auth.Methods 记为 [提供方, idp_mfa]，计入二次验证。只对应用信任其 MFA 的提供方设置，例如租户自己的企业 IdP。
	TrustEmail    bool           // 提供方对 Email 有管理权：第三方账号还没有绑定、EmailVerified 并且 Email 属于当前租户的某个账号时，直接绑定给那个账号并登录。只对验证过邮箱域名的企业 IdP 设置；Google、GitHub 等公共提供方保持 false，否则任何人都能用声称别人邮箱的账号登录别人的账号
}

// externalData 是保存在注册凭证中的、对方确认过的邮箱。
type externalData struct {
	Email string `json:"email,omitempty"`
}

// Identifier 返回第三方账号对应的登录标识（Kind 为 Provider，Value 为 Subject），提供方名称不合法时返回错误。
func (ext External) Identifier() (Identifier, error) {
	switch ext.Provider {
	case KindEmail, KindPhone, KindUsername:
		return Identifier{}, errors.Newf("login: %q cannot be an external provider", ext.Provider)
	}
	id, err := Identifier{Kind: ext.Provider, Value: ext.Subject}.Normalize()
	if err != nil {
		return Identifier{}, errors.Wrapf(err, "login: external account %s/%s", ext.Provider, ext.Subject)
	}
	return id, nil
}

// External 用第三方账号登录。调用前应用必须已经确认 ext 来自提供方，例如 login/oauth 校验过 ID token。
//
// 账号已经绑定时登录成功，返回 Outcome.Subject；第三方账号由对方负责身份验证，跳过二次验证。
// 还没有绑定时返回 Outcome.Proof：交给 Register 注册新账号（对方确认过的邮箱同时作为登录标识），
// 或者交给 Link 绑定到已登录的账号。
//
// 框架不按邮箱把第三方账号自动关联到已有账号（ext.TrustEmail 除外）：别人可以用一个声称同一邮箱的第三方账号借此登录。
// 邮箱已属于其他账号时 Register 返回 ErrTaken，应用提示用户先用原来的方式登录，再绑定第三方账号。
func (r *Realm) External(ctx context.Context, ext External) (Outcome, error) {
	id, err := ext.Identifier()
	if err != nil {
		return Outcome{}, err
	}
	tenant := r.tenant(ctx)
	if _, err := r.allow(ctx, id.Kind); err != nil {
		if errors.Is(err, ErrMethodNotAllowed) {
			if recErr := r.recordEvent(ctx, r.db, Event{
				Tenant:         tenant,
				Event:          EventSignInFailed,
				Method:         id.Kind,
				Reason:         ReasonMethodNotAllowed,
				IdentifierKind: id.Kind,
				Identifier:     id.Value,
			}); recErr != nil {
				return Outcome{}, recErr
			}
		}
		return Outcome{}, err
	}
	owner, err := r.owner(ctx, r.db, tenant, id)
	if err != nil {
		return Outcome{}, err
	}
	if owner == "" && ext.TrustEmail && ext.EmailVerified {
		if owner, err = r.linkByEmail(ctx, tenant, id, ext.Email); err != nil {
			return Outcome{}, err
		}
	}
	if owner != "" {
		methods := []string{id.Kind}
		if ext.TwoFactor {
			methods = append(methods, MethodIdPMFA)
		}
		return r.authenticated(ctx, r.db, owner, tenant, false, id, methods...)
	}

	var data externalData
	if ext.EmailVerified {
		if email, err := Email(ext.Email).Normalize(); err == nil {
			data.Email = email.Value
		}
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return Outcome{}, errors.Wrap(err, "login: encode external account")
	}
	rid, err := uuid.NewV7()
	if err != nil {
		return Outcome{}, errors.Wrap(err, "login: new id")
	}
	secret := token()
	now := r.now().UTC()
	row := &challengeRow{
		ID: rid, Purpose: purposeExternal, SubjectType: string(r.opts.Type), Tenant: tenant,
		Kind: id.Kind, Value: id.Value, ProofHash: sha(secret), Data: string(encoded),
		ExpiresAt: now.Add(r.opts.ProofTTL), Timestamps: database.Timestamps{CreatedAt: now},
	}
	if _, err := r.db.NewInsert().Model(row).Exec(ctx); err != nil {
		return Outcome{}, errors.Wrap(err, "login: save external account")
	}
	return Outcome{Proof: rid.String() + "." + secret}, nil
}

// linkByEmail 把第三方账号 id 绑定给邮箱 email 在 tenant 中所属的账号，返回这个账号；邮箱没有注册时返回空字符串。
func (r *Realm) linkByEmail(ctx context.Context, tenant string, id Identifier, email string) (string, error) {
	addr, err := Email(email).Normalize()
	if err != nil {
		return "", nil
	}
	owner, err := r.owner(ctx, r.db, tenant, addr)
	if err != nil || owner == "" {
		return "", err
	}
	if err := r.attach(ctx, r.db, tenant, id, owner, true); err != nil {
		return "", err
	}
	return owner, r.markVerified(ctx, r.db, tenant, addr)
}

// proven 返回完成凭证证明的全部登录标识：验证码证明的标识；第三方账号，以及对方确认过的邮箱。
func (c *challengeRow) proven() ([]Identifier, error) {
	ids := []Identifier{c.identifier()}
	if c.Purpose != purposeExternal || c.Data == "" {
		return ids, nil
	}
	var data externalData
	if err := json.Unmarshal([]byte(c.Data), &data); err != nil {
		return nil, errors.Wrap(err, "login: decode external account")
	}
	if data.Email != "" {
		ids = append(ids, Identifier{Kind: KindEmail, Value: data.Email})
	}
	return ids, nil
}
