package card

import (
	"fmt"
)

type VoteInteractionCard struct {
	Source       *CardSource      `json:"source,omitempty"`
	MainTitle    *CardTitle       `json:"main_title,omitempty"`
	TaskID       string           `json:"-"` // 仅兼容业务方输入，组装协议帧时忽略。
	Checkbox     CardCheckbox     `json:"checkbox"`
	SubmitButton CardSubmitButton `json:"submit_button"`
}

func (*VoteInteractionCard) kind() Type          { return VoteInteraction }
func (c *VoteInteractionCard) interactive() bool { return true }
func (c *VoteInteractionCard) validate() error {
	if err := common(c.Source, c.MainTitle, "", nil, nil); err != nil {
		return err
	}
	if err := c.SubmitButton.validate(); err != nil {
		return err
	}
	box := c.Checkbox
	if !keyOK(box.QuestionKey) {
		return invalid("checkbox.question_key")
	}
	if box.Mode != 0 && box.Mode != 1 {
		return invalid("checkbox.mode")
	}
	if len(box.OptionList) < 1 || len(box.OptionList) > 20 {
		return invalid("checkbox.option_list")
	}
	selected := 0
	ids := make(map[string]bool)
	for i, o := range box.OptionList {
		if !validCardText(o.ID) || len(o.ID) > 128 || ids[o.ID] || !validCardText(o.Text) {
			return invalid(fmt.Sprintf("checkbox.option_list[%d]", i))
		}
		ids[o.ID] = true
		if o.IsChecked {
			selected++
		}
	}
	if box.Mode == 0 && selected > 1 {
		return invalid("checkbox.option_list")
	}
	return nil
}
